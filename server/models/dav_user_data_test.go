package models

import (
	json "encoding/json"
	os "os"
	filepath "path/filepath"
	strconv "strconv"
	testing "testing"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
)

// davCopyFixture is an owner, Alice with a primary library (files, an
// attachment row, an item) and a labelled second one, and Bob with nothing.
func davCopyFixture( t *testing.T ) ( store *db.Store , owner *User , alice *User , bob *User ) {
	t.Helper()
	store = testStore( t )
	var err error
	if owner , err = CreateUser( store , "Owner" , RoleAdmin ); err != nil { t.Fatal( err ) }
	if alice , err = CreateUser( store , "Alice" , RoleUser ); err != nil { t.Fatal( err ) }
	if bob , err = CreateUser( store , "Bob Lee" , RoleUser ); err != nil { t.Fatal( err ) }
	if _ , err = CreateDAVLibrary( store , alice.ID , "alice" , "" , true , 0 ); err != nil { t.Fatal( err ) }
	if _ , err = CreateDAVLibrary( store , alice.ID , "alice-work" , "Work" , true , 0 ); err != nil { t.Fatal( err ) }
	if err = NoteDAVZip( store , alice.ID , "ABCD2345" , 3 ); err != nil { t.Fatal( err ) }
	if _ , err = UpsertLibrary( store , alice.ID , LibraryKindItem , []LibraryInput{ { Key: "ABCD2345" , Version: 1 , Data: json.RawMessage( `{"key":"ABCD2345","itemType":"book","title":"A Book"}` ) } } ); err != nil { t.Fatal( err ) }
	folder := filepath.Join( store.Dir() , config.WebDAVDirName , strconv.FormatUint( alice.ID , 10 ) , "zotero" )
	if err = os.MkdirAll( folder , 0o700 ); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( folder , "ABCD2345.zip" ) , []byte( "zip" ) , 0o600 ); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( folder , davReservedFilePrefix + "upload-1" ) , []byte( "half" ) , 0o600 ); err != nil { t.Fatal( err ) }
	return
}

func davPart( t *testing.T , report CopyReport , name string ) ( part PartReport ) {
	t.Helper()
	for _ , part = range report.Parts {
		if part.Name == name { return }
	}
	t.Fatalf( "no %s part in %+v" , name , report.Parts )
	return
}

func TestCopyingDAVLibrariesMakesNewLibrariesWithTheirData( t *testing.T ) {
	store , owner , alice , bob := davCopyFixture( t )
	report , err := CopyUserData( store , bob.ID , alice.ID , owner.ID , CopyOptions{} )
	if err != nil { t.Fatal( err ) }
	if part := davPart( t , report , "webdav_libraries" ); part.Copied != 2 || part.Skipped != 0 {
		t.Fatalf( "copied %d, skipped %d; want 2, 0" , part.Copied , part.Skipped )
	}
	libraries , err := ListDAVLibrariesForOwner( store , bob.ID )
	if err != nil { t.Fatal( err ) }
	if len( libraries ) != 2 { t.Fatalf( "bob has %d libraries, want 2" , len( libraries ) ) }
	primary := libraries[ 0 ]
	if primary.ID != bob.ID || primary.Name != "bob-lee" || libraries[ 1 ].Name != "bob-lee-2" || libraries[ 1 ].Label != "Work" {
		t.Fatalf( "libraries = %+v , %+v" , primary , libraries[ 1 ] )
	}
	if record , get_err := GetLibraryRecord( store , bob.ID , LibraryKindItem , "ABCD2345" ); get_err != nil || record.Title != "A Book" {
		t.Fatalf( "item = %+v , %v" , record , get_err )
	}
	if rev , _ , _ := LibraryRev( store , bob.ID ); rev == 0 { t.Fatal( "the change number did not come along" ) }
	if row , get_err := GetDAVAttachment( store , bob.ID , "ABCD2345" ); get_err != nil || row.HasZip == false {
		t.Fatalf( "attachment row = %+v , %v" , row , get_err )
	}
	root := filepath.Join( store.Dir() , config.WebDAVDirName , strconv.FormatUint( bob.ID , 10 ) , "zotero" )
	if raw , read_err := os.ReadFile( filepath.Join( root , "ABCD2345.zip" ) ); read_err != nil || string( raw ) != "zip" {
		t.Fatalf( "copied file = %q , %v" , raw , read_err )
	}
	if _ , stat_err := os.Stat( filepath.Join( root , davReservedFilePrefix + "upload-1" ) ); stat_err == nil {
		t.Fatal( "an upload temp file was copied" )
	}
	// Alice's own are untouched, and still hers.
	if account , _ := DAVAccountByName( store , "alice" ); account == nil || account.UserID != alice.ID { t.Fatal( "alice lost her name" ) }
}

func TestADryRunCopyOfDAVLibrariesWritesNothing( t *testing.T ) {
	store , owner , alice , bob := davCopyFixture( t )
	report , err := CopyUserData( store , bob.ID , alice.ID , owner.ID , CopyOptions{ DryRun: true } )
	if err != nil { t.Fatal( err ) }
	if part := davPart( t , report , "webdav_libraries" ); part.Copied != 2 { t.Fatalf( "dry run counted %d, want 2" , part.Copied ) }
	if libraries , _ := ListDAVLibrariesForOwner( store , bob.ID ); len( libraries ) != 0 { t.Fatalf( "dry run kept %d libraries" , len( libraries ) ) }
	if _ , stat_err := os.Stat( filepath.Join( store.Dir() , config.WebDAVDirName , strconv.FormatUint( bob.ID , 10 ) ) ); stat_err == nil {
		t.Fatal( "dry run wrote a folder" )
	}
}

func TestCopiedDAVLibrariesFollowTheLabelClashRule( t *testing.T ) {
	store , owner , alice , bob := davCopyFixture( t )
	if _ , err := CreateDAVLibrary( store , bob.ID , "bob" , "Work" , true , 0 ); err != nil { t.Fatal( err ) }
	report , err := CopyUserData( store , bob.ID , alice.ID , owner.ID , CopyOptions{ OnNameClash: ClashSkip } )
	if err != nil { t.Fatal( err ) }
	part := davPart( t , report , "webdav_libraries" )
	if part.Copied != 1 || part.Skipped != 1 || len( part.Clashes ) != 1 || part.Clashes[ 0 ] != "Work" {
		t.Fatalf( "skip: part = %+v; want the primary copied and Work skipped" , part )
	}
	if libraries , _ := ListDAVLibrariesForOwner( store , bob.ID ); len( libraries ) != 2 || libraries[ 1 ].Name != "bob-2" {
		t.Fatalf( "libraries = %+v" , libraries )
	}
	report , err = CopyUserData( store , bob.ID , alice.ID , owner.ID , CopyOptions{} )
	if err != nil { t.Fatal( err ) }
	if part = davPart( t , report , "webdav_libraries" ); part.Copied != 2 { t.Fatalf( "suffix: part = %+v" , part ) }
	labels := map[ string ]bool{}
	libraries , _ := ListDAVLibrariesForOwner( store , bob.ID )
	for _ , library := range libraries { labels[ library.Label ] = true }
	if labels[ "Work (from Alice)" ] == false { t.Fatalf( "no suffixed label in %+v" , labels ) }
}

func TestCopiedDAVLibrariesStopAtTheLimit( t *testing.T ) {
	store , owner , alice , bob := davCopyFixture( t )
	if _ , err := CreateDAVLibrary( store , bob.ID , "bob" , "" , true , 0 ); err != nil { t.Fatal( err ) }
	saved := DAVLibraryLimit
	DAVLibraryLimit = func() ( limit int ) { return 2 }
	t.Cleanup( func() { DAVLibraryLimit = saved } )
	report , err := CopyUserData( store , bob.ID , alice.ID , owner.ID , CopyOptions{} )
	if err != nil { t.Fatal( err ) }
	if part := davPart( t , report , "webdav_libraries" ); part.Copied != 1 || part.Skipped != 1 {
		t.Fatalf( "part = %+v; want one copied and one over the limit" , part )
	}
}

func TestDAVLibrariesAreNotMirroredAndAppPasswordsAreNeverCopied( t *testing.T ) {
	found := map[ string ]UserData{}
	for _ , part := range userDataParts { found[ part.Name ] = part }
	if part , ok := found[ "webdav_libraries" ]; ok == false || part.Mirror != nil || part.NotMirrored == "" {
		t.Fatalf( "webdav_libraries = %+v" , part )
	}
	for name := range found {
		if name == "webdav_passwords" || name == "dav_passwords" { t.Fatalf( "%s is registered" , name ) }
	}
}
