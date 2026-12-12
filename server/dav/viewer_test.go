package dav

import (
	http "net/http"
	httptest "net/http/httptest"
	testing "testing"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
	models "zoterowebdav/server/models"
)

// setRole changes an account's role in place, as an admin's demotion does.
func setRole( t *testing.T , store *db.Store , user_id uint64 , role string ) {
	t.Helper()
	err := store.UpdateValue( db.BucketUsers , encryption.Uint64ToBytes( user_id ) ,
		func() any { return &models.User{} } ,
		func( item any ) ( mutate_err error ) {
			item.( *models.User ).Role = role
			return
		} )
	if err != nil { t.Fatal( err ) }
}

// An app password made while the account could write keeps reading after
// the account becomes a viewer, but every write method is refused from the
// next request on; promoted again, it writes again. A disabled account is
// refused outright, reads included.
func TestAViewersOldAppPasswordReadsButNeverWrites( t *testing.T ) {
	cfg := testConfig( t )
	manager := openManager( t , cfg )
	instance , err := manager.Create( "A" )
	if err != nil { t.Fatal( err ) }
	store := acquire( t , manager , instance.IID )
	account , password := davUser( t , store , "ada" )
	server := New( manager , config.NewStaticHolder( cfg ) , nil )
	file := "/ada/zotero/ABCD2345.prop"
	if status , reply := call( t , server , "PUT" , file , "ada" , password , []byte( "before" ) ); status != http.StatusCreated { t.Fatalf( "put as user: %d %s" , status , reply ) }

	setRole( t , store , account.UserID , models.RoleViewer )
	if status , reply := call( t , server , "GET" , file , "ada" , password , nil ); status != http.StatusOK || string( reply ) != "before" { t.Fatalf( "get as viewer: %d %s" , status , reply ) }
	listing := httptest.NewRequest( "PROPFIND" , "/ada/zotero/" , nil )
	listing.SetBasicAuth( "ada" , password )
	listing.Header.Set( "Depth" , "1" )
	recorder := httptest.NewRecorder()
	server.ServeHTTP( recorder , listing )
	if recorder.Code != http.StatusMultiStatus { t.Fatalf( "propfind as viewer: %d" , recorder.Code ) }
	writes := []struct{ method , path string ; body []byte }{
		{ "PUT" , file , []byte( "after" ) },
		{ "PUT" , "/ada/zotero/WXYZ2345.prop" , []byte( "new" ) },
		{ "DELETE" , file , nil },
		{ "MKCOL" , "/ada/new/" , nil },
		{ "MOVE" , file , nil },
		{ "COPY" , file , nil },
		{ "PROPPATCH" , file , []byte( "<x/>" ) },
		{ "LOCK" , file , []byte( "<x/>" ) },
		{ "UNLOCK" , file , nil },
	}
	for _ , write := range writes {
		if status , _ := call( t , server , write.method , write.path , "ada" , password , write.body ); status != http.StatusForbidden {
			t.Fatalf( "%s %s as viewer: %d, want 403" , write.method , write.path , status )
		}
	}
	if status , reply := call( t , server , "GET" , file , "ada" , password , nil ); status != http.StatusOK || string( reply ) != "before" { t.Fatalf( "the file changed: %d %s" , status , reply ) }

	setRole( t , store , account.UserID , models.RoleUser )
	if status , reply := call( t , server , "PUT" , file , "ada" , password , []byte( "again" ) ); status != http.StatusCreated && status != http.StatusNoContent { t.Fatalf( "put after promotion: %d %s" , status , reply ) }
	if status , reply := call( t , server , "GET" , file , "ada" , password , nil ); status != http.StatusOK || string( reply ) != "again" { t.Fatalf( "get after promotion: %d %s" , status , reply ) }

	if err = models.SetUserDisabled( store , account.UserID , true ); err != nil { t.Fatal( err ) }
	for _ , method := range []string{ "GET" , "PUT" } {
		if status , _ := call( t , server , method , file , "ada" , password , []byte( "x" ) ); status != http.StatusUnauthorized { t.Fatalf( "%s while disabled: %d, want 401" , method , status ) }
	}
}
