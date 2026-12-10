package control

import (
	errors "errors"
	log "log"
	http "net/http"
	os "os"
	time "time"

	dav "zoterowebdav/server/dav"
	db "zoterowebdav/server/db"
	models "zoterowebdav/server/models"
)

// WebDAV over the control socket: what `manage dav-*` needs while the server
// runs. The same models calls as the WebDAV screen, so the rules are one set.
// Each acts in the instance X-Instance names (--instance); WebDAV accounts
// live in instances only, so control ("c") is refused.

// ErrNoDAVInControl is a WebDAV command aimed at control.db.
var ErrNoDAVInControl = errors.New( "WebDAV libraries live in instances: name one with --instance <id>" )

func refuseControl( store *db.Store ) ( err error ) {
	if store.Scope() == models.ControlScope { err = ErrNoDAVInControl }
	return
}

// makeFolder creates a library's folder, and zotero/ in it, so Zotero's
// Verify Server finds it. A failure is only reported: the WebDAV server makes
// it on the first request anyway.
func makeFolder( store *db.Store , library_id uint64 ) {
	if err := os.MkdirAll( dav.ZoteroFolder( dav.Dir( store ) , library_id ) , 0o700 ); err != nil {
		log.Printf( "[webdav] could not create the folder of library %d yet: %v" , library_id , err )
	}
}

// DAVAccountResponse is an account's WebDAV folder.
type DAVAccountResponse struct {
	LibraryID   uint64 `json:"library_id"`
	Label       string `json:"label,omitempty"`
	UserID      uint64 `json:"user_id"`
	DisplayName string `json:"display_name"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	QuotaBytes  *int64 `json:"quota_bytes,omitempty"`
	UsedBytes   int64  `json:"used_bytes"`
}

// DAVPasswordResponse is an app password, with its credential when it was
// just made.
type DAVPasswordResponse struct {
	ID         string     `json:"id"`
	UserID     uint64     `json:"user_id"`
	Username   string     `json:"username"`
	Name       string     `json:"name"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Credential string     `json:"credential,omitempty"`
}

type DAVNameRequest struct {
	Name string `json:"name"`
}

type DAVPasswordRequest struct {
	// Library is the WebDAV name of one of the account's libraries; empty
	// is its first.
	Library       string `json:"library,omitempty"`
	Name          string `json:"name"`
	ExpiresInDays int    `json:"expires_in_days"`
}

func DAVAccountFrom( account *models.DAVAccount , display_name string ) ( result DAVAccountResponse ) {
	result = DAVAccountResponse{ LibraryID: account.ID , Label: account.Label , UserID: account.UserID , DisplayName: display_name , Name: account.Name , Enabled: account.Enabled , QuotaBytes: account.QuotaBytes , UsedBytes: account.UsedBytes }
	return
}

// SetDAVName gives an account its WebDAV name, or renames it, the way the
// WebDAV screen does. enabled is webdav.enabled_by_default, for a new one.
func SetDAVName( store *db.Store , user_id uint64 , name string , enabled bool ) ( result DAVAccountResponse , err error ) {
	if err = refuseControl( store ); err != nil { return }
	user , err := models.GetUser( store , user_id )
	if err != nil { return }
	account , _ , err := models.ClaimDAVName( store , user_id , name , enabled , true )
	if err != nil { return }
	makeFolder( store , account.ID )
	result = DAVAccountFrom( account , user.DisplayName )
	return
}

// DAVLibraryRequest is the body of POST /v1/webdav/{id}/libraries.
type DAVLibraryRequest struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
}

// CreateDAVLibrary makes another WebDAV library for an account, the way the
// WebDAV screen does. limit is webdav.max_libraries_per_user.
func CreateDAVLibrary( store *db.Store , user_id uint64 , name string , label string , enabled bool , limit int ) ( result DAVAccountResponse , err error ) {
	if err = refuseControl( store ); err != nil { return }
	user , err := models.GetUser( store , user_id )
	if err != nil { return }
	account , err := models.CreateDAVLibrary( store , user_id , name , label , enabled , limit )
	if err != nil { return }
	makeFolder( store , account.ID )
	result = DAVAccountFrom( account , user.DisplayName )
	return
}

// CreateDAVPassword makes an app password for one of an account's
// libraries: library is its WebDAV name, empty for the first.
func CreateDAVPassword( store *db.Store , user_id uint64 , library string , name string , days int ) ( result DAVPasswordResponse , err error ) {
	if err = refuseControl( store ); err != nil { return }
	if name == "" || len( name ) > 80 || days < 0 || days > 3650 {
		err = errors.New( "name must be 1-80 characters and days 0 (never) to 3650" )
		return
	}
	library_id := user_id
	if library != "" {
		found , find_err := models.DAVAccountByName( store , library )
		if find_err != nil || found.UserID != user_id {
			err = db.ErrNotFound
			return
		}
		library_id = found.ID
	}
	credential , password , err := models.IssueDAVPassword( store , user_id , library_id , name , time.Duration( days ) * 24 * time.Hour )
	if err != nil { return }
	account , err := models.GetDAVAccount( store , library_id )
	if err != nil { return }
	result = DAVPasswordResponse{ ID: password.ID , UserID: user_id , Username: account.Name , Name: password.Name , ExpiresAt: password.ExpiresAt , Credential: credential }
	return
}

// ListDAV is every account with a WebDAV folder.
func ListDAV( store *db.Store ) ( results []DAVAccountResponse , err error ) {
	if err = refuseControl( store ); err != nil { return }
	accounts , err := models.ListDAVAccounts( store )
	if err != nil { return }
	users , err := models.ListUsers( store )
	if err != nil { return }
	names := map[ uint64 ]string{}
	for _ , user := range users { names[ user.ID ] = user.DisplayName }
	results = []DAVAccountResponse{}
	for _ , account := range accounts {
		results = append( results , DAVAccountFrom( account , names[ account.UserID ] ) )
	}
	return
}

func ( server *Server ) handleListDAV( w http.ResponseWriter , r *http.Request ) {
	store , release , ok := server.scoped( w , r )
	if ok == false { return }
	defer release()
	results , err := ListDAV( store )
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is( err , ErrNoDAVInControl ) { status = http.StatusBadRequest }
		writeError( w , status , err.Error() )
		return
	}
	writeJSON( w , http.StatusOK , results )
}

func ( server *Server ) handleSetDAVName( w http.ResponseWriter , r *http.Request ) {
	user_id , ok := pathUserID( w , r )
	if ok == false { return }
	store , release , ok := server.scoped( w , r )
	if ok == false { return }
	defer release()
	body := DAVNameRequest{}
	if decodeBody( w , r , &body ) == false { return }
	result , err := SetDAVName( store , user_id , body.Name , server.cfg().WebDAV.EnabledByDefault )
	if err != nil {
		writeError( w , davStatus( err ) , err.Error() )
		return
	}
	writeJSON( w , http.StatusOK , result )
}

func ( server *Server ) handleCreateDAVPassword( w http.ResponseWriter , r *http.Request ) {
	user_id , ok := pathUserID( w , r )
	if ok == false { return }
	store , release , ok := server.scoped( w , r )
	if ok == false { return }
	defer release()
	body := DAVPasswordRequest{}
	if decodeBody( w , r , &body ) == false { return }
	result , err := CreateDAVPassword( store , user_id , body.Library , body.Name , body.ExpiresInDays )
	if err != nil {
		writeError( w , davStatus( err ) , err.Error() )
		return
	}
	writeJSON( w , http.StatusOK , result )
}

func ( server *Server ) handleCreateDAVLibrary( w http.ResponseWriter , r *http.Request ) {
	user_id , ok := pathUserID( w , r )
	if ok == false { return }
	store , release , ok := server.scoped( w , r )
	if ok == false { return }
	defer release()
	body := DAVLibraryRequest{}
	if decodeBody( w , r , &body ) == false { return }
	cfg := server.cfg()
	result , err := CreateDAVLibrary( store , user_id , body.Name , body.Label , cfg.WebDAV.EnabledByDefault , cfg.WebDAV.MaxLibraries )
	if err != nil {
		writeError( w , davStatus( err ) , err.Error() )
		return
	}
	writeJSON( w , http.StatusOK , result )
}

func davStatus( err error ) ( status int ) {
	status = http.StatusBadRequest
	if errors.Is( err , db.ErrNotFound ) { status = http.StatusNotFound }
	if errors.Is( err , ErrNoDAVInControl ) { status = http.StatusBadRequest }
	return
}

func ( client *Client ) ListDAV() ( results []DAVAccountResponse , err error ) {
	err = client.do( http.MethodGet , "/v1/webdav" , nil , &results )
	return
}

func ( client *Client ) SetDAVName( user_id uint64 , name string ) ( result DAVAccountResponse , err error ) {
	err = client.do( http.MethodPost , userPath( user_id , "name" ) , DAVNameRequest{ Name: name } , &result )
	return
}

func ( client *Client ) CreateDAVPassword( user_id uint64 , library string , name string , days int ) ( result DAVPasswordResponse , err error ) {
	err = client.do( http.MethodPost , userPath( user_id , "passwords" ) , DAVPasswordRequest{ Library: library , Name: name , ExpiresInDays: days } , &result )
	return
}

func ( client *Client ) CreateDAVLibrary( user_id uint64 , name string , label string ) ( result DAVAccountResponse , err error ) {
	err = client.do( http.MethodPost , userPath( user_id , "libraries" ) , DAVLibraryRequest{ Name: name , Label: label } , &result )
	return
}

func userPath( user_id uint64 , what string ) ( result string ) {
	result = "/v1/webdav/" + uintText( user_id ) + "/" + what
	return
}
