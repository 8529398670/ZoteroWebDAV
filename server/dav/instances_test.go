package dav

import (
	bytes "bytes"
	io "io"
	http "net/http"
	httptest "net/http/httptest"
	os "os"
	filepath "path/filepath"
	strconv "strconv"
	strings "strings"
	testing "testing"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
	instances "zoterowebdav/server/instances"
	models "zoterowebdav/server/models"
)

func TestMain( m *testing.M ) {
	encryption.UseCheapBcryptForTests()
	os.Exit( m.Run() )
}

func testConfig( t *testing.T ) ( cfg *config.Config ) {
	t.Helper()
	dir := t.TempDir()
	cfg = &config.Config{
		ProjectName:   "Test",
		AppDir:        dir,
		DatabasePath:  filepath.Join( dir , config.DatabaseFileName ),
		SecretKey:     strings.Repeat( "ab" , 32 ),
		EncryptAtRest: true,
		Instances:     config.InstancesConfig{ MaxOpen: 4 },
		WebDAV: config.WebDAVConfig{
			Enabled:       true,
			EncryptAtRest: true,
			MaxFileBytes:  1 << 20,
			RatePerSecond: 100,
			RateBurst:     100,
		},
	}
	return
}

func openManager( t *testing.T , cfg *config.Config ) ( manager *instances.Manager ) {
	t.Helper()
	manager , err := instances.Open( cfg )
	if err != nil { t.Fatal( err ) }
	t.Cleanup( func() { manager.Close() } )
	return
}

func acquire( t *testing.T , manager *instances.Manager , iid string ) ( store *db.Store ) {
	t.Helper()
	store , release , err := manager.Acquire( iid )
	if err != nil { t.Fatal( err ) }
	t.Cleanup( release )
	return
}

// davUser gives a new account in store the WebDAV name and an app password.
func davUser( t *testing.T , store *db.Store , name string ) ( account *models.DAVAccount , password string ) {
	t.Helper()
	user , err := models.CreateUser( store , "Ada" , models.RoleUser )
	if err != nil { t.Fatal( err ) }
	account , _ , err = models.ClaimDAVName( store , user.ID , name , true , true )
	if err != nil { t.Fatal( err ) }
	password , _ , err = models.IssueDAVPassword( store , user.ID , account.ID , "Zotero" , 0 )
	if err != nil { t.Fatal( err ) }
	return
}

func call( t *testing.T , server *Server , method string , path string , name string , password string , body []byte ) ( status int , reply []byte ) {
	t.Helper()
	request := httptest.NewRequest( method , path , bytes.NewReader( body ) )
	request.SetBasicAuth( name , password )
	if body != nil { request.ContentLength = int64( len( body ) ) }
	recorder := httptest.NewRecorder()
	server.ServeHTTP( recorder , request )
	status = recorder.Code
	reply , _ = io.ReadAll( recorder.Body )
	return
}

// Two instances may each have a library of the same name. An app password
// reaches only its own instance's library, folder and master key, and one
// with another instance's scope, the control scope or no scope at all is
// refused like a wrong password.
func TestAnAppPasswordReachesOnlyItsOwnInstance( t *testing.T ) {
	cfg := testConfig( t )
	manager := openManager( t , cfg )
	first , err := manager.Create( "A" )
	if err != nil { t.Fatal( err ) }
	second , err := manager.Create( "B" )
	if err != nil { t.Fatal( err ) }
	store_a , store_b := acquire( t , manager , first.IID ) , acquire( t , manager , second.IID )
	account_a , password_a := davUser( t , store_a , "ada" )
	_ , password_b := davUser( t , store_b , "ada" )
	if strings.HasPrefix( password_a , first.IID + "." ) == false { t.Fatalf( "an app password names its instance: %s" , password_a ) }

	server := New( manager , config.NewStaticHolder( cfg ) , nil )
	path := "/ada/zotero/ABCD2345.prop"
	if status , reply := call( t , server , "PUT" , path , "ada" , password_a , []byte( "in A" ) ); status != http.StatusCreated { t.Fatalf( "put in A: %d %s" , status , reply ) }
	if status , reply := call( t , server , "GET" , path , "ada" , password_a , nil ); status != http.StatusOK || string( reply ) != "in A" { t.Fatalf( "get in A: %d %s" , status , reply ) }
	if status , _ := call( t , server , "GET" , path , "ada" , password_b , nil ); status != http.StatusNotFound { t.Fatalf( "B's library of the same name sees A's file: %d" , status ) }

	// The file is in A's own folder, encrypted under A's master key.
	on_disk := filepath.Join( instances.Dir( cfg.AppDir , first.IID ) , config.WebDAVDirName , strconv.FormatUint( account_a.ID , 10 ) , "zotero" , "ABCD2345.prop" )
	raw , err := os.ReadFile( on_disk )
	if err != nil { t.Fatal( err ) }
	if encryption.IsSegmented( raw ) == false { t.Fatal( "the file is not encrypted" ) }
	master_a , _ := models.DAVMasterKey( store_a )
	master_b , _ := models.DAVMasterKey( store_b )
	if master_a == "" || master_a == master_b { t.Fatal( "each instance needs its own master key" ) }

	parts := strings.Split( password_a , "." )
	for _ , forged := range []string{ second.IID + "." + parts[ 1 ] + "." + parts[ 2 ] , models.ControlScope + "." + parts[ 1 ] + "." + parts[ 2 ] , parts[ 1 ] + "." + parts[ 2 ] } {
		if status , _ := call( t , server , "GET" , path , "ada" , forged , nil ); status != http.StatusUnauthorized { t.Fatalf( "%s: %d" , forged , status ) }
	}
}

// A server from before instances keeps its WebDAV: the folders move into the
// instance with the database, the master key is resealed under the
// instance's root, and an app password handed out before still opens the
// encrypted files, until legacy credentials end.
func TestMovingAnOldServerKeepsWebDAVWorking( t *testing.T ) {
	cfg := testConfig( t )
	legacy , err := db.Open( cfg )
	if err != nil { t.Fatal( err ) }
	if _ , err = models.CreateUser( legacy , "Claire" , models.RoleAdmin ); err != nil { t.Fatal( err ) }
	if _ , err = models.EnsureOwner( legacy ); err != nil { t.Fatal( err ) }
	account , password := davUser( t , legacy , "ada" )
	if strings.Count( password , "." ) != 1 { t.Fatalf( "legacy app passwords are two-part: %s" , password ) }
	master , err := models.DAVMasterKey( legacy )
	if err != nil { t.Fatal( err ) }
	folder := filepath.Join( cfg.AppDir , config.WebDAVDirName , strconv.FormatUint( account.ID , 10 ) , "zotero" )
	os.MkdirAll( folder , 0o700 )
	sealed := &bytes.Buffer{}
	writer , err := encryption.NewSegmentWriter( sealed , master )
	if err != nil { t.Fatal( err ) }
	writer.Write( []byte( "from before" ) )
	if err = writer.Close(); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( folder , "ABCD2345.prop" ) , sealed.Bytes() , 0o600 ); err != nil { t.Fatal( err ) }
	legacy.Close()

	manager := openManager( t , cfg )
	iid , on := manager.Legacy()
	if on == false { t.Fatal( "legacy credentials should be on" ) }
	if _ , err = os.Stat( filepath.Join( cfg.AppDir , config.WebDAVDirName ) ); os.IsNotExist( err ) == false { t.Fatal( "dav/ was left in the app directory" ) }
	store := acquire( t , manager , iid )
	moved , err := models.DAVMasterKey( store )
	if err != nil || moved != master { t.Fatalf( "the master key did not survive the move: %v" , err ) }

	server := New( manager , config.NewStaticHolder( cfg ) , nil )
	if status , reply := call( t , server , "GET" , "/ada/zotero/ABCD2345.prop" , "ada" , password , nil ); status != http.StatusOK || string( reply ) != "from before" { t.Fatalf( "legacy password after the move: %d %s" , status , reply ) }
	if manager.LegacyUsed() != 1 { t.Fatalf( "the legacy app password was not counted: %d" , manager.LegacyUsed() ) }

	if err = manager.EndLegacy(); err != nil { t.Fatal( err ) }
	if status , _ := call( t , server , "GET" , "/ada/zotero/ABCD2345.prop" , "ada" , password , nil ); status != http.StatusUnauthorized { t.Fatalf( "legacy password after legacy ended: %d" , status ) }
}
