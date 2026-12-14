package models

import (
	errors "errors"
	fmt "fmt"
	io "io"
	io_fs "io/fs"
	os "os"
	filepath "path/filepath"
	strconv "strconv"
	strings "strings"
	time "time"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
)

// What an account's data is, for copying it to another account
// (POST /api/admin/users/{id}/copy-from) and for mirrors:
//
//   - webdav_libraries: each WebDAV library the account owns, with its
//     attachment index, its metadata library (items, collections, change
//     numbers, tombstones) and its files, copied as a new library of the
//     target under a new WebDAV name. Copied, never mirrored.
//   - library_open: how the Library screen opens a file, a setting: copied
//     only to an account that never chose, never mirrored.
//   - WebDAV passwords are credentials and are never registered: the target
//     makes its own for the copies.
//   - The instance's WebDAV master key (BucketDAVKeys) belongs to nobody.
//
// A move to another instance carries both parts too (dav_transfer.go).
func init() {
	RegisterUserData( UserData{ Name: "webdav_libraries" , Copy: copyDAVLibraries , NotMirrored: davLibrariesNotMirrored , Export: exportDAVLibraries , Import: importDAVLibraries , Left: leftDAVLibraries , fileBytes: davBytes{} } )
	RegisterUserData( UserData{ Name: "library_open" , Copy: copyLibraryOpen , NotMirrored: settingsNotMirrored , Export: exportLibraryOpen , Import: importLibraryOpen , Left: leftLibraryOpen } )
}

// copyLibraryOpen gives to from's choice, only when to has not made one.
func copyLibraryOpen( tx *db.Tx , from *User , to *User , ids *IDMap , options CopyOptions ) ( report PartReport , err error ) {
	if from.LibraryOpen == "" { return }
	if to.LibraryOpen != "" {
		report.Skipped = 1
		return
	}
	to.LibraryOpen = from.LibraryOpen
	report.Copied = 1
	err = tx.Put( db.BucketUsers , encryption.Uint64ToBytes( to.ID ) , to )
	return
}

const davLibrariesNotMirrored = "a WebDAV library is one Zotero's sync folder: a second Zotero syncing a mirrored copy would undo the first one's changes. Copy it instead"

// DAVLibraryLimit is webdav.max_libraries_per_user as the server runs (0 is
// no limit). routes.New sets it; a copy stops making libraries for an
// account that has as many as it may, and counts the rest as skipped.
var DAVLibraryLimit = func() ( limit int ) { return }

// davReservedFilePrefix is server/dav's reservedPrefix: its upload temp
// files, never copied.
const davReservedFilePrefix = ".zwd-"

// copyDAVLibraries copies from's libraries, primary first, to new libraries
// of to. The target's first library, when it has none, becomes its primary.
// The label follows the clash rule; the WebDAV name is new (names are the
// WebDAV usernames, so the source's stays the source's). The files are hard
// links where the disk allows: WebDAV only ever replaces a file by renaming
// a new one over it, so neither side's later writes reach the other's.
func copyDAVLibraries( tx *db.Tx , from *User , to *User , ids *IDMap , options CopyOptions ) ( report PartReport , err error ) {
	theirs , err := librariesOfTx( tx , from.ID )
	if err != nil { return }
	owned , err := librariesOfTx( tx , to.ID )
	if err != nil { return }
	labels := map[ string ]bool{}
	base := ""
	for _ , library := range owned {
		if library.Label != "" { labels[ nameKey( library.Label ) ] = true }
		if library.Primary() { base = library.Name }
	}
	if base == "" { base = SuggestDAVName( to.DisplayName ) }
	if base == "" { base = "library" }
	limit := DAVLibraryLimit()
	root := filepath.Join( tx.Store().Dir() , config.WebDAVDirName )
	for _ , library := range theirs {
		if limit > 0 && len( owned ) >= limit {
			report.Skipped++
			continue
		}
		label := library.Label
		if label != "" && labels[ nameKey( label ) ] {
			report.Clash( label )
			if options.OnNameClash == ClashSkip {
				report.Skipped++
				continue
			}
			label = options.SuffixedName( label , davLabelMax , func( name string ) bool { return labels[ nameKey( name ) ] } )
		}
		library_id := to.ID
		if len( owned ) > 0 || davFolderInUse( filepath.Join( root , strconv.FormatUint( to.ID , 10 ) ) ) {
			if library_id , err = tx.NextSequence( db.BucketUsers ); err != nil { return }
		}
		name , name_err := freeDAVNameTx( tx , base )
		if name_err != nil {
			err = name_err
			return
		}
		account , _ , claim_err := claimTx( tx , to.ID , library_id , name , library.Enabled , true , true )
		if claim_err != nil {
			err = claim_err
			return
		}
		account.Label = label
		account.QuotaBytes = library.QuotaBytes
		account.UsedBytes = library.UsedBytes
		if err = tx.Put( db.BucketDAVAccounts , encryption.Uint64ToBytes( library_id ) , account ); err != nil { return }
		if err = copyLibraryDataTx( tx , library.ID , library_id ); err != nil { return }
		if options.DryRun == false {
			target := filepath.Join( root , strconv.FormatUint( library_id , 10 ) )
			options.Undo( func() { os.RemoveAll( target ) } )
			if err = linkDAVTree( filepath.Join( root , strconv.FormatUint( library.ID , 10 ) ) , target ); err != nil { return }
		}
		owned = append( owned , account )
		if label != "" { labels[ nameKey( label ) ] = true }
		ids.SetID( "webdav_libraries" , library.ID , library_id )
		report.Copied++
	}
	return
}

// freeDAVNameTx is base if no library has it, else base-2, base-3, ...
func freeDAVNameTx( tx *db.Tx , base string ) ( name string , err error ) {
	for number := 1; number < 100000; number++ {
		name = base
		if number > 1 {
			suffix := "-" + strconv.Itoa( number )
			cut := base
			if len( cut ) + len( suffix ) > 32 { cut = strings.TrimRight( cut[ :32 - len( suffix ) ] , "-" ) }
			name = cut + suffix
		}
		if ValidDAVName( name ) != nil { continue }
		switch get_err := tx.Get( db.BucketDAVNames , []byte( name ) , &davNameRecord{} ); {
		case errors.Is( get_err , db.ErrNotFound ):
			return
		case get_err != nil:
			err = get_err
			return
		}
	}
	err = ErrDAVNameTaken
	return
}

// copyLibraryDataTx copies one library's attachment index and metadata
// library to another id, change numbers and tombstones as they are.
func copyLibraryDataTx( tx *db.Tx , from_id uint64 , to_id uint64 ) ( err error ) {
	prefix := encryption.Uint64ToBytes( from_id )
	moved := func( key []byte ) ( result []byte ) {
		result = append( encryption.Uint64ToBytes( to_id ) , key[ len( prefix ): ]... )
		return
	}
	type entry struct {
		bucket string
		key    []byte
		value  any
	}
	// Read first, then write: bolt's cursors do not survive writes to the
	// bucket they walk.
	copies := []entry{}
	collect := func( bucket string , newItem func() any ) ( scan_err error ) {
		scan_err = tx.ForEachPrefix( bucket , prefix , nil , newItem , func( key []byte , item any ) bool {
			copies = append( copies , entry{ bucket: bucket , key: moved( key ) , value: item } )
			return true
		} )
		return
	}
	if err = collect( db.BucketDAVAttachments , func() any { return &DAVAttachment{} } ); err != nil { return }
	if err = collect( db.BucketLibrary , func() any { return &LibraryRecord{} } ); err != nil { return }
	if err = collect( db.BucketLibraryRevs , func() any { return &libraryRevEntry{} } ); err != nil { return }
	for _ , copied := range copies {
		if err = tx.Put( copied.bucket , copied.key , copied.value ); err != nil { return }
	}
	meta := &libraryMeta{}
	switch get_err := tx.Get( db.BucketLibraryMeta , prefix , meta ); {
	case get_err == nil:
		err = tx.Put( db.BucketLibraryMeta , encryption.Uint64ToBytes( to_id ) , meta )
	case errors.Is( get_err , db.ErrNotFound ) == false:
		err = get_err
	}
	return
}

// davFolderInUse is true when a library folder has anything in it but an
// empty zotero/.
func davFolderInUse( folder string ) ( used bool ) {
	entries , err := os.ReadDir( folder )
	if err != nil { return }
	for _ , entry := range entries {
		if entry.Name() != "zotero" { return true }
		inner , _ := os.ReadDir( filepath.Join( folder , "zotero" ) )
		if len( inner ) > 0 { return true }
	}
	return
}

// linkDAVTree makes target a copy of source (which may not exist yet): each
// file hard-linked, or copied where a link cannot be made. WebDAV's upload
// temp files are left out. target must not exist.
func linkDAVTree( source string , target string ) ( err error ) {
	if _ , stat_err := os.Lstat( target ); stat_err == nil {
		err = fmt.Errorf( "library folder %s already exists" , target )
		return
	}
	if err = os.MkdirAll( filepath.Join( target , "zotero" ) , 0o700 ); err != nil { return }
	err = filepath.WalkDir( source , func( path string , entry io_fs.DirEntry , walk_err error ) ( step_err error ) {
		if walk_err != nil {
			if path == source && errors.Is( walk_err , io_fs.ErrNotExist ) { return io_fs.SkipAll }
			return walk_err
		}
		if path == source { return }
		if strings.HasPrefix( entry.Name() , davReservedFilePrefix ) {
			if entry.IsDir() { return io_fs.SkipDir }
			return
		}
		rel , _ := filepath.Rel( source , path )
		full := filepath.Join( target , rel )
		switch {
		case entry.IsDir():
			step_err = os.MkdirAll( full , 0o700 )
		case entry.Type().IsRegular():
			if os.Link( path , full ) != nil { step_err = copyDAVFile( path , full ) }
		}
		return
	} )
	return
}

func copyDAVFile( source string , target string ) ( err error ) {
	in , err := os.Open( source )
	if err != nil { return }
	defer in.Close()
	info , err := in.Stat()
	if err != nil { return }
	out , err := os.OpenFile( target , os.O_WRONLY | os.O_CREATE | os.O_EXCL , 0o600 )
	if err != nil { return }
	if _ , err = io.Copy( out , in ); err != nil {
		out.Close()
		return
	}
	if err = out.Close(); err != nil { return }
	err = os.Chtimes( target , time.Now() , info.ModTime() )
	return
}
