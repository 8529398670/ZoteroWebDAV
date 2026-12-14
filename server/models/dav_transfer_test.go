package models

import (
	tar "archive/tar"
	bytes "bytes"
	gzip "compress/gzip"
	json "encoding/json"
	errors "errors"
	io "io"
	os "os"
	filepath "path/filepath"
	strconv "strconv"
	testing "testing"
	time "time"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
)

// davTransferFixture is davCopyFixture plus what a move must carry beyond
// it: a second file in a folder of its own, an empty folder, a file in the
// second library, a tombstone, an app password and a library_open choice.
func davTransferFixture( t *testing.T ) ( store *db.Store , alice *User , libraries []*DAVAccount , mtime time.Time ) {
	t.Helper()
	store , _ , alice , _ = davCopyFixture( t )
	var err error
	if libraries , err = ListDAVLibrariesForOwner( store , alice.ID ); err != nil || len( libraries ) != 2 { t.Fatalf( "libraries = %+v , %v" , libraries , err ) }
	root := filepath.Join( store.Dir() , config.WebDAVDirName , strconv.FormatUint( alice.ID , 10 ) )
	if err = os.MkdirAll( filepath.Join( root , "papers" , "2024" ) , 0o700 ); err != nil { t.Fatal( err ) }
	if err = os.MkdirAll( filepath.Join( root , "empty" ) , 0o700 ); err != nil { t.Fatal( err ) }
	pdf := filepath.Join( root , "papers" , "2024" , "paper.pdf" )
	if err = os.WriteFile( pdf , []byte( "%PDF-1.7 some bytes" ) , 0o600 ); err != nil { t.Fatal( err ) }
	mtime = time.Date( 2024 , 3 , 4 , 5 , 6 , 7 , 0 , time.UTC )
	if err = os.Chtimes( pdf , mtime , mtime ); err != nil { t.Fatal( err ) }
	second := filepath.Join( store.Dir() , config.WebDAVDirName , strconv.FormatUint( libraries[ 1 ].ID , 10 ) , "zotero" )
	if err = os.MkdirAll( second , 0o700 ); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( second , "WXYZ2345.zip" ) , []byte( "second zip" ) , 0o600 ); err != nil { t.Fatal( err ) }
	if err = NoteDAVZip( store , libraries[ 1 ].ID , "WXYZ2345" , 10 ) ; err != nil { t.Fatal( err ) }
	if _ , err = UpsertLibrary( store , alice.ID , LibraryKindItem , []LibraryInput{ { Key: "GONE2345" , Version: 2 , Data: json.RawMessage( `{"key":"GONE2345","itemType":"book","title":"Deleted"}` ) } } ); err != nil { t.Fatal( err ) }
	if _ , err = DeleteLibraryRecord( store , alice.ID , LibraryKindItem , "GONE2345" ); err != nil { t.Fatal( err ) }
	if _ , _ , err = IssueDAVPassword( store , alice.ID , alice.ID , "zotero" , 0 ); err != nil { t.Fatal( err ) }
	trash := filepath.Join( store.Dir() , config.WebDAVTrashDirName , strconv.FormatUint( alice.ID , 10 ) )
	if err = os.MkdirAll( trash , 0o700 ); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( trash , "binned" ) , []byte( "x" ) , 0o600 ); err != nil { t.Fatal( err ) }
	alice.LibraryOpen = LibraryOpenDownload
	if err = store.Put( db.BucketUsers , encryption.Uint64ToBytes( alice.ID ) , alice ); err != nil { t.Fatal( err ) }
	return
}

func exportBundle( t *testing.T , store *db.Store , user_id uint64 ) ( bundle []byte ) {
	t.Helper()
	var out bytes.Buffer
	if err := ExportUserData( store , user_id , 0 , &out , func( manifest *TransferManifest ) {} ); err != nil { t.Fatal( err ) }
	return out.Bytes()
}

func importedPart( t *testing.T , report ImportReport , name string ) ( part ImportedPart ) {
	t.Helper()
	for _ , part = range report.Parts {
		if part.Name == name { return }
	}
	t.Fatalf( "no %s in %+v" , name , report.Parts )
	return
}

func TestDAVLibrariesMoveWithTheirFilesRecordsAndSettings( t *testing.T ) {
	source , alice , from , mtime := davTransferFixture( t )
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	bundle := exportBundle( t , source , alice.ID )

	report , err := ImportUserData( target , bob.ID , 0 , bytes.NewReader( bundle ) , TransferImportOptions{ Room: -1 } )
	if err != nil { t.Fatal( err ) }
	if part := importedPart( t , report , "webdav_libraries" ); part.Imported != 2 || part.Skipped != 0 { t.Fatalf( "webdav_libraries = %+v" , part ) }
	if part := importedPart( t , report , "library_open" ); part.Imported != 1 { t.Fatalf( "library_open = %+v" , part ) }

	libraries , err := ListDAVLibrariesForOwner( target , bob.ID )
	if err != nil || len( libraries ) != 2 { t.Fatalf( "bob's libraries = %+v , %v" , libraries , err ) }
	primary , second := libraries[ 0 ] , libraries[ 1 ]
	if primary.ID != bob.ID || primary.Name != "alice" || second.Name != "alice-work" || second.Label != "Work" || primary.Enabled == false {
		t.Fatalf( "libraries = %+v , %+v" , primary , second )
	}
	root := filepath.Join( target.Dir() , config.WebDAVDirName , strconv.FormatUint( primary.ID , 10 ) )
	if raw , read_err := os.ReadFile( filepath.Join( root , "papers" , "2024" , "paper.pdf" ) ); read_err != nil || string( raw ) != "%PDF-1.7 some bytes" { t.Fatalf( "paper.pdf = %q , %v" , raw , read_err ) }
	if info , stat_err := os.Stat( filepath.Join( root , "papers" , "2024" , "paper.pdf" ) ); stat_err != nil || info.ModTime().Equal( mtime ) == false { t.Fatalf( "paper.pdf time = %v , %v; want %v" , info , stat_err , mtime ) }
	if raw , read_err := os.ReadFile( filepath.Join( root , "zotero" , "ABCD2345.zip" ) ); read_err != nil || string( raw ) != "zip" { t.Fatalf( "zip = %q , %v" , raw , read_err ) }
	if info , stat_err := os.Stat( filepath.Join( root , "empty" ) ); stat_err != nil || info.IsDir() == false { t.Fatalf( "empty folder = %v , %v" , info , stat_err ) }
	if _ , stat_err := os.Stat( filepath.Join( root , "zotero" , davReservedFilePrefix + "upload-1" ) ); stat_err == nil { t.Fatal( "an upload temp file moved" ) }
	if raw , read_err := os.ReadFile( filepath.Join( target.Dir() , config.WebDAVDirName , strconv.FormatUint( second.ID , 10 ) , "zotero" , "WXYZ2345.zip" ) ); read_err != nil || string( raw ) != "second zip" { t.Fatalf( "second library zip = %q , %v" , raw , read_err ) }
	if used := primary.UsedBytes; used != int64( len( "%PDF-1.7 some bytes" ) + len( "zip" ) ) { t.Fatalf( "used = %d" , used ) }

	if row , get_err := GetDAVAttachment( target , primary.ID , "ABCD2345" ); get_err != nil || row.HasZip == false { t.Fatalf( "attachment = %+v , %v" , row , get_err ) }
	if item , get_err := GetLibraryRecord( target , primary.ID , LibraryKindItem , "ABCD2345" ); get_err != nil || item.Title != "A Book" { t.Fatalf( "item = %+v , %v" , item , get_err ) }
	if tomb , get_err := GetLibraryRecord( target , primary.ID , LibraryKindItem , "GONE2345" ); get_err != nil || tomb.Deleted == false { t.Fatalf( "tombstone = %+v , %v" , tomb , get_err ) }
	was , _ , _ := LibraryRev( source , from[ 0 ].ID )
	if rev , _ , _ := LibraryRev( target , primary.ID ); rev != was || rev == 0 { t.Fatalf( "rev = %d, source had %d" , rev , was ) }
	if changes , _ , change_err := LibraryChanges( target , primary.ID , 0 , 100 ); change_err != nil || len( changes ) != 2 { t.Fatalf( "changes = %d , %v; want the item and the tombstone" , len( changes ) , change_err ) }
	if passwords , _ := ListDAVPasswordsForUser( target , bob.ID ); len( passwords ) != 0 { t.Fatalf( "%d app passwords came along" , len( passwords ) ) }
	if moved , _ := GetUser( target , bob.ID ); moved.LibraryOpen != LibraryOpenDownload { t.Fatalf( "library_open = %q" , moved.LibraryOpen ) }
	if left , _ := os.ReadDir( filepath.Join( target.UploadsDir() , "transfers" ) ); len( left ) != 0 { t.Fatalf( "%d staged files left" , len( left ) ) }

	// The source is as it was until the account is deleted as moved.
	if kept , _ := ListDAVLibrariesForOwner( source , alice.ID ); len( kept ) != 2 { t.Fatal( "the export changed the source" ) }
	sourceRoot := filepath.Join( source.Dir() , config.WebDAVDirName )
	if _ , err = DeleteMovedUser( source , alice.ID , 0 ); err != nil { t.Fatal( err ) }
	if _ , get_err := GetUser( source , alice.ID ); errors.Is( get_err , db.ErrNotFound ) == false { t.Fatalf( "alice is still there: %v" , get_err ) }
	for _ , library := range from {
		id := strconv.FormatUint( library.ID , 10 )
		if _ , get_err := GetDAVAccount( source , library.ID ); errors.Is( get_err , db.ErrNotFound ) == false { t.Fatalf( "library %s is still there: %v" , id , get_err ) }
		for _ , folder := range []string{ filepath.Join( sourceRoot , id ) , filepath.Join( source.Dir() , config.WebDAVTrashDirName , id ) } {
			if _ , stat_err := os.Stat( folder ); stat_err == nil { t.Fatalf( "%s is still there" , folder ) }
		}
		if row , _ := GetDAVAttachment( source , library.ID , "ABCD2345" ); row != nil { t.Fatal( "an attachment row is still there" ) }
		if rows , _ , _ := LibraryChanges( source , library.ID , 0 , 10 ); len( rows ) != 0 { t.Fatal( "library records are still there" ) }
	}
	if account , _ := DAVAccountByName( source , "alice" ); account != nil { t.Fatal( "the name is still taken at the source" ) }
	if passwords , _ := ListDAVPasswordsForUser( source , alice.ID ); len( passwords ) != 0 { t.Fatal( "app passwords are still there" ) }
}

func TestADryRunImportOfDAVLibrariesWritesNothing( t *testing.T ) {
	source , alice , _ , _ := davTransferFixture( t )
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	report , err := ImportUserData( target , bob.ID , 0 , bytes.NewReader( exportBundle( t , source , alice.ID ) ) , TransferImportOptions{ DryRun: true , Room: -1 } )
	if err != nil { t.Fatal( err ) }
	if part := importedPart( t , report , "webdav_libraries" ); part.Imported != 2 { t.Fatalf( "dry run counted %+v" , part ) }
	if libraries , _ := ListDAVLibrariesForOwner( target , bob.ID ); len( libraries ) != 0 { t.Fatalf( "dry run kept %d libraries" , len( libraries ) ) }
	for _ , folder := range []string{ filepath.Join( target.Dir() , config.WebDAVDirName ) , filepath.Join( target.UploadsDir() , "transfers" ) } {
		if entries , _ := os.ReadDir( folder ); len( entries ) != 0 { t.Fatalf( "dry run left %d entries in %s" , len( entries ) , folder ) }
	}
	if moved , _ := GetUser( target , bob.ID ); moved.LibraryOpen != "" { t.Fatal( "dry run kept library_open" ) }
}

func TestImportedDAVFilesAreEncryptedWhenTheTargetEncrypts( t *testing.T ) {
	source , alice , _ , _ := davTransferFixture( t )
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	saved := DAVEncryptAtRest
	DAVEncryptAtRest = func() ( on bool ) { return true }
	t.Cleanup( func() { DAVEncryptAtRest = saved } )
	if _ , err = ImportUserData( target , bob.ID , 0 , bytes.NewReader( exportBundle( t , source , alice.ID ) ) , TransferImportOptions{ Room: -1 } ); err != nil { t.Fatal( err ) }
	path := filepath.Join( target.Dir() , config.WebDAVDirName , strconv.FormatUint( bob.ID , 10 ) , "papers" , "2024" , "paper.pdf" )
	on_disk , err := os.ReadFile( path )
	if err != nil || encryption.IsSegmented( on_disk ) == false || bytes.Contains( on_disk , []byte( "some bytes" ) ) { t.Fatalf( "the file is not encrypted on disk: %v" , err ) }

	// And a move out of an instance that encrypts reads the plain bytes.
	again , err := CreateUser( source , "Cara" , RoleUser )
	if err != nil { t.Fatal( err ) }
	if _ , err = CreateDAVLibrary( source , again.ID , "cara" , "" , true , 0 ); err != nil { t.Fatal( err ) }
	master , err := DAVMasterKey( source )
	if err != nil { t.Fatal( err ) }
	var sealed bytes.Buffer
	writer , err := encryption.NewSegmentWriter( &sealed , master )
	if err != nil { t.Fatal( err ) }
	if _ , err = writer.Write( []byte( "secret zip" ) ); err != nil { t.Fatal( err ) }
	if err = writer.Close(); err != nil { t.Fatal( err ) }
	folder := filepath.Join( source.Dir() , config.WebDAVDirName , strconv.FormatUint( again.ID , 10 ) , "zotero" )
	if err = os.MkdirAll( folder , 0o700 ); err != nil { t.Fatal( err ) }
	if err = os.WriteFile( filepath.Join( folder , "SECR2345.zip" ) , sealed.Bytes() , 0o600 ); err != nil { t.Fatal( err ) }
	DAVEncryptAtRest = func() ( on bool ) { return false }
	dana , err := CreateUser( target , "Dana" , RoleUser )
	if err != nil { t.Fatal( err ) }
	if _ , err = ImportUserData( target , dana.ID , 0 , bytes.NewReader( exportBundle( t , source , again.ID ) ) , TransferImportOptions{ Room: -1 } ); err != nil { t.Fatal( err ) }
	plain , err := os.ReadFile( filepath.Join( target.Dir() , config.WebDAVDirName , strconv.FormatUint( dana.ID , 10 ) , "zotero" , "SECR2345.zip" ) )
	if err != nil || string( plain ) != "secret zip" { t.Fatalf( "moved file = %q , %v" , plain , err ) }
}

func TestAnImportPastTheLibraryLimitIsRefusedWhole( t *testing.T ) {
	source , alice , _ , _ := davTransferFixture( t )
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	saved := DAVLibraryLimit
	DAVLibraryLimit = func() ( limit int ) { return 1 }
	t.Cleanup( func() { DAVLibraryLimit = saved } )
	_ , err = ImportUserData( target , bob.ID , 0 , bytes.NewReader( exportBundle( t , source , alice.ID ) ) , TransferImportOptions{ Room: -1 } )
	var refusal *Refusal
	if errors.As( err , &refusal ) == false || refusal.Status != 409 { t.Fatalf( "err = %v; want a 409 refusal" , err ) }
	if libraries , _ := ListDAVLibrariesForOwner( target , bob.ID ); len( libraries ) != 0 { t.Fatal( "a library was kept" ) }
	for _ , folder := range []string{ filepath.Join( target.Dir() , config.WebDAVDirName ) , filepath.Join( target.UploadsDir() , "transfers" ) } {
		if entries , _ := os.ReadDir( folder ); len( entries ) != 0 { t.Fatalf( "%d entries left in %s" , len( entries ) , folder ) }
	}
}

func TestImportedDAVLibrariesFollowTheLabelClashRuleAndKeepTheirNamesWhenFree( t *testing.T ) {
	source , alice , _ , _ := davTransferFixture( t )
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	if _ , err = CreateDAVLibrary( target , bob.ID , "alice" , "Work" , true , 0 ); err != nil { t.Fatal( err ) }
	bundle := exportBundle( t , source , alice.ID )
	report , err := ImportUserData( target , bob.ID , 0 , bytes.NewReader( bundle ) , TransferImportOptions{ OnNameClash: ClashSkip , Room: -1 } )
	if err != nil { t.Fatal( err ) }
	if part := importedPart( t , report , "webdav_libraries" ); part.Imported != 1 || part.Skipped != 1 || len( part.Clashes ) != 1 || part.Clashes[ 0 ] != "Work" { t.Fatalf( "skip: %+v" , part ) }
	libraries , _ := ListDAVLibrariesForOwner( target , bob.ID )
	if len( libraries ) != 2 || libraries[ 1 ].Name != "alice-2" { t.Fatalf( "the taken name was not numbered: %+v" , libraries ) }
	if left , _ := os.ReadDir( filepath.Join( target.UploadsDir() , "transfers" ) ); len( left ) != 0 { t.Fatalf( "%d staged files left after a skipped library" , len( left ) ) }
	report , err = ImportUserData( target , bob.ID , 0 , bytes.NewReader( bundle ) , TransferImportOptions{ Room: -1 } )
	if err != nil { t.Fatal( err ) }
	labels := map[ string ]bool{}
	libraries , _ = ListDAVLibrariesForOwner( target , bob.ID )
	for _ , library := range libraries { labels[ library.Label ] = true }
	if len( libraries ) != 4 || labels[ "Work (from Alice)" ] == false { t.Fatalf( "suffix: %d libraries , labels %+v" , len( libraries ) , labels )  }
}

func TestADAVBundleThatLiesIsABadBundle( t *testing.T ) {
	target := testStore( t )
	bob , err := CreateUser( target , "Bob" , RoleUser )
	if err != nil { t.Fatal( err ) }
	source , alice , _ , _ := davTransferFixture( t )
	good := exportBundle( t , source , alice.ID )
	// The same account, with each kind of line damaged in turn.
	damaged := map[ string ]func( line map[ string ]any ) ( keep bool ){
		"path climbs": func( line map[ string ]any ) bool { if line[ "kind" ] == "file" { line[ "path" ] = "../../x" } ; return true },
		"file missing from the bundle": func( line map[ string ]any ) bool { if line[ "kind" ] == "file" { line[ "file_id" ] = "nope" } ; return true },
		"size lies": func( line map[ string ]any ) bool { if line[ "kind" ] == "file" { line[ "size" ] = 1 } ; return true },
		"name reserved": func( line map[ string ]any ) bool { if line[ "kind" ] == "library" { line[ "account" ].( map[ string ]any )[ "name" ] = "admin" } ; return true },
		"line without its library": func( line map[ string ]any ) bool { return line[ "kind" ] != "library" },
	}
	for label , change := range damaged {
		bundle := rewriteDAVPart( t , good , change )
		_ , err = ImportUserData( target , bob.ID , 0 , bytes.NewReader( bundle ) , TransferImportOptions{ Room: -1 } )
		var refusal *Refusal
		if errors.As( err , &refusal ) == false || refusal.Code != "bad_bundle" { t.Fatalf( "%s: err = %v; want bad_bundle" , label , err ) }
		if libraries , _ := ListDAVLibrariesForOwner( target , bob.ID ); len( libraries ) != 0 { t.Fatalf( "%s: a library was kept" , label ) }
		for _ , folder := range []string{ filepath.Join( target.Dir() , config.WebDAVDirName ) , filepath.Join( target.UploadsDir() , "transfers" ) } {
			if entries , _ := os.ReadDir( folder ); len( entries ) != 0 { t.Fatalf( "%s: %d entries left in %s" , label , len( entries ) , folder ) }
		}
	}
}

// rewriteDAVPart is bundle with each line of its webdav_libraries part passed
// through change (which may edit it, or drop it by returning false), and the
// manifest's count put right, so the bundle fails only for what change did.
func rewriteDAVPart( t *testing.T , bundle []byte , change func( line map[ string ]any ) ( keep bool ) ) ( rewritten []byte ) {
	t.Helper()
	zipped , err := gzip.NewReader( bytes.NewReader( bundle ) )
	if err != nil { t.Fatal( err ) }
	type entry struct {
		header *tar.Header
		data   []byte
	}
	entries := []entry{}
	reader := tar.NewReader( zipped )
	for {
		header , next_err := reader.Next()
		if next_err == io.EOF { break }
		if next_err != nil { t.Fatal( next_err ) }
		data , read_err := io.ReadAll( reader )
		if read_err != nil { t.Fatal( read_err ) }
		entries = append( entries , entry{ header: header , data: data } )
	}
	kept := 0
	for index := range entries {
		if entries[ index ].header.Name != "parts/webdav_libraries.jsonl" { continue }
		var out bytes.Buffer
		for _ , raw := range bytes.Split( bytes.TrimRight( entries[ index ].data , "\n" ) , []byte( "\n" ) ) {
			line := map[ string ]any{}
			if err = json.Unmarshal( raw , &line ); err != nil { t.Fatal( err ) }
			if change( line ) == false { continue }
			encoded , _ := json.Marshal( line )
			out.Write( append( encoded , '\n' ) )
			kept++
		}
		entries[ index ].data = out.Bytes()
		entries[ index ].header.Size = int64( out.Len() )
	}
	for index := range entries {
		if entries[ index ].header.Name != "manifest.json" { continue }
		manifest := &TransferManifest{}
		if err = json.Unmarshal( entries[ index ].data , manifest ); err != nil { t.Fatal( err ) }
		for part := range manifest.Parts {
			if manifest.Parts[ part ].Name == "webdav_libraries" { manifest.Parts[ part ].Records = kept }
		}
		entries[ index ].data , _ = json.Marshal( manifest )
		entries[ index ].header.Size = int64( len( entries[ index ].data ) )
	}
	var out bytes.Buffer
	writer := gzip.NewWriter( &out )
	archive := tar.NewWriter( writer )
	for _ , each := range entries {
		if err = archive.WriteHeader( each.header ); err != nil { t.Fatal( err ) }
		if _ , err = archive.Write( each.data ); err != nil { t.Fatal( err ) }
	}
	if err = archive.Close(); err != nil { t.Fatal( err ) }
	if err = writer.Close(); err != nil { t.Fatal( err ) }
	rewritten = out.Bytes()
	return
}
