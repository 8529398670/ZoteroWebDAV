// Package dav is the WebDAV server: Zotero's file sync, and any other WebDAV
// client, each person in their own folder.
//
// It is a plain net/http server on its own port (webdav.port), not a Fiber
// route. Fiber hands a net/http handler the whole request body as one byte
// slice, capped at server.body_limit_bytes, and a Zotero attachment is one
// zip of up to webdav.max_file_mb -- it has to stream to disk. WebDAV also
// signs in with HTTP Basic auth and an app password, where the app signs in
// with cookies and Bearer keys, so the two share nothing at the door anyway.
// They share the instances, the settings and the activity log, through
// Server. A WebDAV request is bound to the one instance its app password
// names (auth.go), and everything it touches -- the database, the folders,
// the per-account state below -- is that instance's.
//
// The protocol itself is golang.org/x/net/webdav. What this package adds is
// around it:
//
//	server.go   the listener and its timeouts, the per-account state
//	handler.go  each request: headers, method list, maintenance, sign-in,
//	            the account's own folder, rate limit, request checks, logging
//	auth.go     Basic auth with an app password, and refusing guessers
//	fs.go       webdav.FileSystem on <instance dir>/dav/<library id>/: no symlinks,
//	            atomic writes, quota, the attachment index
//	file.go     the files it hands out, plain or encrypted
//	usage.go    how much each folder holds, and reserving room for uploads
//	browse.go   the same folders for the WebDAV screen (list, download, trash)
//	zip.go      one file out of zotero/<KEY>.zip, for the library API
//	reconcile.go the hourly job: usage, index, leftovers, trash, gone accounts
package dav

import (
	context "context"
	errors "errors"
	log "log"
	http "net/http"
	strconv "strconv"
	filepath "path/filepath"
	sync "sync"
	time "time"

	webdav "golang.org/x/net/webdav"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	instances "zoterowebdav/server/instances"
	logs "zoterowebdav/server/logs"
	models "zoterowebdav/server/models"
)

const (
	// readHeaderTimeout bounds a client sending its headers slowly.
	readHeaderTimeout = 10 * time.Second
	// idleTimeout is how long a kept-alive connection waits for its next
	// request. Zotero reuses connections across a sync.
	idleTimeout = 120 * time.Second
	// progressTimeout is how long a body may go without a byte moving, in
	// either direction. There is no limit on a whole request: a 1 GB upload
	// on a slow line takes as long as it takes, so long as it keeps moving.
	progressTimeout = 60 * time.Second
	maxHeaderBytes  = 32 * 1024
	// xmlBodyLimit caps the body of everything but PUT: PROPFIND, PROPPATCH
	// and LOCK bodies are a few hundred bytes of XML.
	xmlBodyLimit = 1024 * 1024
	shutdownWait = 10 * time.Second
)

// Server is the WebDAV side of the app.
type Server struct {
	// Instances is every instance's database. A request borrows the one its
	// app password names, for as long as it runs.
	Instances *instances.Manager
	Settings  *config.Holder
	Logger   *logs.Logger

	// failures counts refused sign-ins per address: five, then fifteen
	// minutes of 429s. Only per address -- an app password is 256 random
	// bits, so guessing gets nowhere, and locking a name would let anyone
	// stop that person's Zotero from syncing.
	failures *models.AttemptGuard[ string ]

	// users is the per-account state, keyed by instance and library id:
	// ids repeat across instances.
	mu    sync.Mutex
	users map[ stateKey ]*userState

	listener *http.Server
}

// stateKey names one account's state: its instance and its library id.
type stateKey struct {
	scope string
	id    uint64
}

// userState is what the server keeps per account while it runs.
type userState struct {
	mu        sync.Mutex
	used      int64
	loaded    bool
	reserved  int64
	locks     webdav.LockSystem
	tokens    float64
	refilled  time.Time
	rootReady bool
}

func New( manager *instances.Manager , settings *config.Holder , logger *logs.Logger ) ( server *Server ) {
	server = &Server{
		Instances: manager,
		Settings:  settings,
		Logger:    logger,
		failures:  models.NewAttemptGuard[ string ]( models.AttemptMaxFailures ),
		users:     map[ stateKey ]*userState{},
	}
	return
}

func ( server *Server ) cfg() ( cfg *config.Config ) {
	cfg = server.Settings.Get()
	return
}

func ( server *Server ) state( store *db.Store , user_id uint64 ) ( state *userState ) {
	key := stateKey{ scope: store.Scope() , id: user_id }
	server.mu.Lock()
	defer server.mu.Unlock()
	state = server.users[ key ]
	if state == nil {
		state = &userState{ locks: webdav.NewMemLS() }
		server.users[ key ] = state
	}
	return
}

// forget drops an account's state, once its folders are gone.
func ( server *Server ) forget( store *db.Store , user_id uint64 ) {
	server.mu.Lock()
	delete( server.users , stateKey{ scope: store.Scope() , id: user_id } )
	server.mu.Unlock()
}

// Dir is the folder every WebDAV library of store's instance is in, beside
// its database and outside storage/ (backups copy storage/ always, and these
// only with webdav files asked for).
func Dir( store *db.Store ) ( dir string ) {
	dir = filepath.Join( store.Dir() , config.WebDAVDirName )
	return
}

// TrashDir is where the WebDAV screen's deletes in store's instance go.
func TrashDir( store *db.Store ) ( dir string ) {
	dir = filepath.Join( store.Dir() , config.WebDAVTrashDirName )
	return
}

// Root is the folder an account's WebDAV files are in.
func ( server *Server ) Root( store *db.Store , user_id uint64 ) ( root string ) {
	root = filepath.Join( Dir( store ) , strconv.FormatUint( user_id , 10 ) )
	return
}

// TrashRoot is where the WebDAV screen's deletes of one account go.
func ( server *Server ) TrashRoot( store *db.Store , user_id uint64 ) ( root string ) {
	root = filepath.Join( TrashDir( store ) , strconv.FormatUint( user_id , 10 ) )
	return
}

// MasterKey is the key encrypted files' keys are sealed with: store's
// instance's own.
func ( server *Server ) MasterKey( store *db.Store ) ( key_hex string , err error ) {
	key_hex , err = models.DAVMasterKey( store )
	return
}

// Listen starts the listener in the background. It returns once the port is
// bound, so a port in use stops the server starting rather than failing
// later in a goroutine nobody watches.
func ( server *Server ) Listen() ( err error ) {
	cfg := server.cfg()
	server.listener = &http.Server{
		Addr:              cfg.WebDAV.ListenAddress(),
		Handler:           server,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New( log.Writer() , "[webdav] " , log.LstdFlags ),
	}
	listening , err := listen( server.listener.Addr )
	if err != nil { return }
	go func() {
		if serve_err := server.listener.Serve( listening ); serve_err != nil && errors.Is( serve_err , http.ErrServerClosed ) == false {
			log.Printf( "[webdav] stopped: %v" , serve_err )
		}
	}()
	return
}

// Close stops accepting requests and waits a while for the ones running.
func ( server *Server ) Close() {
	if server.listener == nil { return }
	ctx , cancel := context.WithTimeout( context.Background() , shutdownWait )
	defer cancel()
	server.listener.Shutdown( ctx )
}
