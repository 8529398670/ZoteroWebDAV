package models

import (
	tar "archive/tar"
	bufio "bufio"
	errors "errors"
	fmt "fmt"
	io "io"
	io_fs "io/fs"
	log "log"
	os "os"
	filepath "path/filepath"
	strconv "strconv"
	strings "strings"
	time "time"
	utf8 "unicode/utf8"

	config "zoterowebdav/server/config"
	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
)

// The WebDAV parts of a move to another instance (transfer.go, AUTH-79 to
// AUTH-89).
//
// webdav_libraries. A library belongs to one account and nobody else uses
// it (what Zotero syncs to it is that person's; a view link signs in as the
// account, it does not share the library), so by the house rule every
// library the account owns moves: its records and its files go into the
// bundle, and Left removes both at the source once the move has succeeded.
//
// The part's lines are JSON objects of one shape (davTransferRecord), each
// library as a run: its "library" line, then its "attachment" rows (the
// attachment index), its metadata "record"s (items, collections and
// tombstones, which carry their own change numbers; the change index is
// rebuilt from them), its "dir"s and its "file"s. A file line names the
// bundle entry its bytes are in, files/<file_id>, which come ahead of every
// part's lines; davBytes carries them. Bytes are read in plain, whether the
// source keeps them encrypted at rest or not, and written as the target's
// own webdav.encrypt_at_rest says, under the target's own master key: two
// instances never share one.
//
// What does not move, as in a copy: app passwords (credentials: the person
// makes new ones for the new libraries), a library's name lock, and the
// WebDAV trash (deleted files waiting out webdav.trash_days). The library's
// WebDAV name stays the same when the target has it free, and is numbered
// (name-2, ...) when it does not, since a name is the WebDAV user name and
// is unique per instance.
//
// Nothing is skipped silently, because Left removes whatever the source
// carried: a library that would take the account past
// webdav.max_libraries_per_user refuses the import (409 conflict), a file
// line whose bytes the bundle does not hold is a bad bundle. The clash rule
// for labels is the copy's: suffix and merge number the label, skip leaves
// the library out (and says so), and then it is the sender's choice.
//
// library_open is a setting in the account's record: moved as a copy gives
// it, only to an account that never chose.

// DAVEncryptAtRest is webdav.encrypt_at_rest as the server runs. routes.New
// sets it; a file an import writes is encrypted when it is on.
var DAVEncryptAtRest = func() ( on bool ) { return }

// The kinds of line in the webdav_libraries part.
const (
	davLineLibrary    = "library"
	davLineAttachment = "attachment"
	davLineRecord     = "record"
	davLineDir        = "dir"
	davLineFile       = "file"

	// davRelMax is the longest relative path a file or folder may have.
	davRelMax = 4096
)

// davTransferAccount is a library's own settings in a "library" line.
type davTransferAccount struct {
	Name       string     `json:"name"`
	Label      string     `json:"label,omitempty"`
	Enabled    bool       `json:"enabled"`
	QuotaBytes *int64     `json:"quota_bytes,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	// Rev is the library's last change number, PurgedRev the newest
	// tombstone purged.
	Rev       uint64 `json:"rev,omitempty"`
	PurgedRev uint64 `json:"purged_rev,omitempty"`
}

// davTransferRecord is one line of the part. Library is the source's id of
// the library the line belongs to; the other fields go with the kind.
type davTransferRecord struct {
	Kind       string              `json:"kind"`
	Library    uint64              `json:"library"`
	Account    *davTransferAccount `json:"account,omitempty"`
	Attachment *DAVAttachment      `json:"attachment,omitempty"`
	Record     *LibraryRecord      `json:"record,omitempty"`
	// Path is relative to the library's folder, with / between its parts.
	Path string `json:"path,omitempty"`
	// FileID names the bundle entry files/<file_id>; Size is the file's
	// plain size and MTime its modification time, in unix nanoseconds.
	FileID string `json:"file_id,omitempty"`
	Size   int64  `json:"size,omitempty"`
	MTime  int64  `json:"mtime,omitempty"`
}

// davTreeEntry is one folder or file under a library's folder.
type davTreeEntry struct {
	Rel   string
	Full  string
	Dir   bool
	Size  int64
	MTime int64
}

// davCleanRel is nil for a path a library folder may hold: relative, clean,
// with nothing that climbs, hides a reserved name or breaks on another
// system.
func davCleanRel( rel string ) ( err error ) {
	if rel == "" || len( rel ) > davRelMax || utf8.ValidString( rel ) == false {
		err = errors.New( "its path is empty, too long or not valid text" )
		return
	}
	for _ , part := range strings.Split( rel , "/" ) {
		switch {
		case part == "" || part == "." || part == "..":
			err = errors.New( "its path has an empty, . or .. part" )
		case len( part ) > 255:
			err = errors.New( "a part of its path is longer than 255 bytes" )
		case strings.HasPrefix( part , davReservedFilePrefix ):
			err = errors.New( "its path has a name this server keeps for itself" )
		}
		for _ , character := range part {
			if character < 0x20 || character == 0x7f || character == '\\' { err = errors.New( "its path has a control character or a backslash" ) }
		}
		if err != nil { return }
	}
	return
}

// davMasterKeyTx is the instance's WebDAV master key as hex, read-only: ""
// when it has none yet (then no file in it is encrypted by this server).
func davMasterKeyTx( tx *db.Tx ) ( key_hex string , err error ) {
	record := &davKeyRecord{}
	if err = tx.Get( db.BucketDAVKeys , []byte( davMasterRecord ) , record ); err != nil {
		if errors.Is( err , db.ErrNotFound ) { err = nil }
		return
	}
	key_hex , err = encryption.ChaChaDecryptBase64String( encryption.SubKey( tx.Store().Root() , encryption.PurposeWebDAV ) , record.SealedKey )
	return
}

// davOpenPlain opens a file for reading its plain bytes: decrypted when it
// is one of this instance's encrypted files, as it is otherwise. size is the
// plain size.
func davOpenPlain( full string , master string ) ( reader io.Reader , size int64 , closer func() , err error ) {
	handle , err := os.Open( full )
	if err != nil { return }
	info , err := handle.Stat()
	if err != nil {
		handle.Close()
		return
	}
	closer = func() { handle.Close() }
	reader , size = io.LimitReader( handle , info.Size() ) , info.Size()
	if master == "" { return }
	if _ , possible := encryption.SegmentedPlainSize( info.Size() ); possible == false { return }
	head := make( []byte , 8 )
	if read , _ := handle.ReadAt( head , 0 ); encryption.IsSegmented( head[ :read ] ) == false { return }
	segments , open_err := encryption.OpenSegments( handle , info.Size() , master )
	if open_err != nil {
		// Starts like one of ours but is not: someone else's encrypted
		// file, stored as it came.
		return
	}
	reader , size = io.NewSectionReader( segments , 0 , segments.Size() ) , segments.Size()
	return
}

// davTreeOf is every folder and file under root that a client could see, in
// a fixed order: no upload temp files, no links or other odd files. A root
// that is not there holds nothing. A path that cannot be carried fails.
func davTreeOf( root string , master string ) ( entries []davTreeEntry , err error ) {
	entries = []davTreeEntry{}
	err = filepath.WalkDir( root , func( full string , entry io_fs.DirEntry , walk_err error ) ( step_err error ) {
		if walk_err != nil {
			if full == root && errors.Is( walk_err , io_fs.ErrNotExist ) { return io_fs.SkipAll }
			return walk_err
		}
		if full == root { return }
		if strings.HasPrefix( entry.Name() , davReservedFilePrefix ) {
			if entry.IsDir() { return io_fs.SkipDir }
			return
		}
		if entry.IsDir() == false && entry.Type().IsRegular() == false { return }
		rel , _ := filepath.Rel( root , full )
		rel = filepath.ToSlash( rel )
		if rel_err := davCleanRel( rel ); rel_err != nil {
			step_err = fmt.Errorf( "%s cannot be carried: %w" , full , rel_err )
			return
		}
		found := davTreeEntry{ Rel: rel , Full: full , Dir: entry.IsDir() }
		if found.Dir == false {
			info , info_err := entry.Info()
			if info_err != nil {
				step_err = info_err
				return
			}
			found.MTime = info.ModTime().UnixNano()
			var closer func()
			if _ , found.Size , closer , step_err = davOpenPlain( full , master ); step_err != nil { return }
			closer()
		}
		entries = append( entries , found )
		return
	} )
	return
}

// davFileID is the bundle entry name of the index'th file of a library.
func davFileID( library_id uint64 , index int ) ( id string ) {
	id = strconv.FormatUint( library_id , 10 ) + "-" + strconv.Itoa( index )
	return
}

// davBytes is the webdav_libraries part's transferBytes.
type davBytes struct{}

// export puts every library file's plain bytes into the bundle as
// files/<library id>-<n>, in the order the part's lines name them.
func ( davBytes ) export( tx *db.Tx , user *User , archive *tar.Writer , when time.Time ) ( err error ) {
	libraries , err := librariesOfTx( tx , user.ID )
	if err != nil { return }
	master , err := davMasterKeyTx( tx )
	if err != nil { return }
	root := filepath.Join( tx.Store().Dir() , config.WebDAVDirName )
	for _ , library := range libraries {
		tree , tree_err := davTreeOf( filepath.Join( root , strconv.FormatUint( library.ID , 10 ) ) , master )
		if tree_err != nil {
			err = tree_err
			return
		}
		index := 0
		for _ , entry := range tree {
			if entry.Dir { continue }
			index++
			reader , size , closer , open_err := davOpenPlain( entry.Full , master )
			if open_err != nil {
				err = fmt.Errorf( "exporting %s of library %s: %w" , entry.Rel , library.Name , open_err )
				return
			}
			err = writeTransferEntry( archive , "files/" + davFileID( library.ID , index ) , size , when )
			if err == nil { _ , err = io.CopyN( archive , reader , size ) }
			closer()
			if err != nil {
				err = fmt.Errorf( "exporting %s of library %s: %w" , entry.Rel , library.Name , err )
				return
			}
		}
	}
	return
}

// davStagedPath is where one staged file waits: in the instance's uploads
// folder, beside its storage, so backups skip it.
func davStagedPath( store *db.Store , id string ) ( path string ) {
	path = filepath.Join( store.UploadsDir() , "transfers" , id )
	return
}

// davTrackedReader keeps the error its source gave, so a failure staging a
// file can be told apart: the bundle's, or the disk's.
type davTrackedReader struct {
	source io.Reader
	err    error
}

func ( tracked *davTrackedReader ) Read( into []byte ) ( count int , err error ) {
	count , err = tracked.source.Read( into )
	if err != nil && errors.Is( err , io.EOF ) == false { tracked.err = err }
	return
}

// stage writes one files/ entry into uploads/transfers/ under a new id,
// encrypted when webdav.encrypt_at_rest is on, or on a dry run reads it and
// writes nothing. A failure reading the bundle is the bundle's refusal; one
// writing the disk is ours. The import places the file in its library's
// folder, or removes it (unstage, keep).
func ( davBytes ) stage( state *transferImport , id string , size int64 , plain io.Reader ) ( err error ) {
	if state.options.Room >= 0 && state.used + size > state.options.Room {
		err = &Refusal{ Status: 413 , Code: "instance_quota" , Message: "this instance has no room left for that account's files" }
		return
	}
	state.used += size
	staged := &stagedFile{ id: encryption.GenerateURLToken( 12 ) , size: size }
	state.staged[ id ] = staged
	state.order = append( state.order , id )
	tracked := &davTrackedReader{ source: plain }
	if state.options.DryRun {
		if _ , err = io.Copy( io.Discard , tracked ); err != nil { err = state.fail( err ) }
		return
	}
	path := davStagedPath( state.store , staged.id )
	if err = os.MkdirAll( filepath.Dir( path ) , 0o700 ); err != nil { return }
	file , err := os.OpenFile( path , os.O_WRONLY | os.O_CREATE | os.O_EXCL , 0o600 )
	if err != nil { return }
	staged.written = true
	buffered := bufio.NewWriterSize( file , 256 * 1024 )
	var sink io.Writer = buffered
	var segments *encryption.SegmentWriter
	if DAVEncryptAtRest() {
		master , key_err := DAVMasterKey( state.store )
		if key_err == nil { segments , key_err = encryption.NewSegmentWriter( buffered , master ) }
		if key_err != nil {
			file.Close()
			err = key_err
			return
		}
		sink = segments
	}
	copied , err := io.Copy( sink , tracked )
	if err == nil && segments != nil { err = segments.Close() }
	if err == nil { err = buffered.Flush() }
	if close_err := file.Close(); err == nil { err = close_err }
	switch {
	case err != nil && tracked.err != nil:
		err = state.fail( tracked.err )
	case err == nil && copied != size:
		err = BadBundle( fmt.Sprintf( "files/%s ends early" , id ) )
	}
	return
}

// unstage removes every staged file still in uploads/transfers/: the import
// was not kept. A file already placed in its library is no longer there.
func ( state *transferImport ) unstage() {
	for _ , source := range state.order {
		if staged := state.staged[ source ]; staged.written { os.Remove( davStagedPath( state.store , staged.id ) ) }
	}
}

// keep is what follows a kept import: the staged files no record placed (a
// library left out under skip) are removed.
func ( state *transferImport ) keep() {
	state.unstage()
}

// exportDAVLibraries writes each library of user's as a run of lines.
func exportDAVLibraries( tx *db.Tx , user *User , out *PartWriter ) ( err error ) {
	libraries , err := librariesOfTx( tx , user.ID )
	if err != nil { return }
	master , err := davMasterKeyTx( tx )
	if err != nil { return }
	root := filepath.Join( tx.Store().Dir() , config.WebDAVDirName )
	for _ , library := range libraries {
		meta := &libraryMeta{}
		if get_err := tx.Get( db.BucketLibraryMeta , encryption.Uint64ToBytes( library.ID ) , meta ); get_err != nil && errors.Is( get_err , db.ErrNotFound ) == false {
			err = get_err
			return
		}
		created := library.CreatedAt
		account := &davTransferAccount{ Name: library.Name , Label: library.Label , Enabled: library.Enabled , QuotaBytes: library.QuotaBytes , Rev: meta.Rev , PurgedRev: meta.PurgedRev }
		if created.IsZero() == false { account.CreatedAt = &created }
		if err = out.Write( davTransferRecord{ Kind: davLineLibrary , Library: library.ID , Account: account } ); err != nil { return }
		prefix := encryption.Uint64ToBytes( library.ID )
		var write_err error
		err = tx.ForEachPrefix( db.BucketDAVAttachments , prefix , nil , func() any { return &DAVAttachment{} } , func( _ []byte , item any ) bool {
			write_err = out.Write( davTransferRecord{ Kind: davLineAttachment , Library: library.ID , Attachment: item.( *DAVAttachment ) } )
			return write_err == nil
		} )
		if err == nil { err = write_err }
		if err != nil { return }
		err = tx.ForEachPrefix( db.BucketLibrary , prefix , nil , func() any { return &LibraryRecord{} } , func( _ []byte , item any ) bool {
			write_err = out.Write( davTransferRecord{ Kind: davLineRecord , Library: library.ID , Record: item.( *LibraryRecord ) } )
			return write_err == nil
		} )
		if err == nil { err = write_err }
		if err != nil { return }
		tree , tree_err := davTreeOf( filepath.Join( root , strconv.FormatUint( library.ID , 10 ) ) , master )
		if tree_err != nil {
			err = tree_err
			return
		}
		index := 0
		for _ , entry := range tree {
			line := davTransferRecord{ Kind: davLineDir , Library: library.ID , Path: entry.Rel }
			if entry.Dir == false {
				index++
				line = davTransferRecord{ Kind: davLineFile , Library: library.ID , Path: entry.Rel , FileID: davFileID( library.ID , index ) , Size: entry.Size , MTime: entry.MTime }
			}
			if err = out.Write( line ); err != nil { return }
		}
	}
	return
}

// davImporting is the library an import is reading the lines of.
type davImporting struct {
	source  uint64
	id      uint64
	skip    bool
	target  string
	account *DAVAccount
	// What it has had so far, so a bundle that repeats itself is refused.
	attachments map[ string ]bool
	records     map[ string ]bool
	revs        map[ uint64 ]bool
	files       map[ string ]bool
	dirs        map[ string ]bool
	max_rev     uint64
	rev         uint64
	purged      uint64
	used        int64
}

// addDir notes a folder and the folders above it; a file of that name is a
// conflict.
func ( current *davImporting ) addDir( rel string ) ( err error ) {
	parts := strings.Split( rel , "/" )
	for count := 1; count <= len( parts ); count++ {
		path := strings.Join( parts[ :count ] , "/" )
		if current.files[ path ] { return BadBundle( fmt.Sprintf( "%q is both a file and a folder" , path ) ) }
		current.dirs[ path ] = true
	}
	return
}

// addFile notes a file; one of that name, or a folder of that name, or a
// file where a folder is needed, is a conflict.
func ( current *davImporting ) addFile( rel string ) ( err error ) {
	if current.files[ rel ] || current.dirs[ rel ] { return BadBundle( fmt.Sprintf( "%q is in a library twice" , rel ) ) }
	current.files[ rel ] = true
	if slash := strings.LastIndex( rel , "/" ); slash > 0 { err = current.addDir( rel[ :slash ] ) }
	return
}

// importDAVLibraries makes a new library of user's for each in the bundle,
// as copyDAVLibraries does: the first becomes the account's primary when it
// has none, the label follows the clash rule, and the account's limit holds
// (as a refusal, since nothing may be dropped silently from a move).
func importDAVLibraries( tx *db.Tx , user *User , in *PartReader , ids *IDMap , options CopyOptions ) ( report PartReport , err error ) {
	state := options.transfer
	if state == nil {
		err = errors.New( "the webdav_libraries part imports only inside an import" )
		return
	}
	owned , err := librariesOfTx( tx , user.ID )
	if err != nil { return }
	labels := map[ string ]bool{}
	for _ , library := range owned {
		if library.Label != "" { labels[ nameKey( library.Label ) ] = true }
	}
	limit := DAVLibraryLimit()
	root := filepath.Join( tx.Store().Dir() , config.WebDAVDirName )
	seen := map[ uint64 ]bool{}
	var current *davImporting

	finish := func() ( finish_err error ) {
		if current == nil || current.skip { return }
		current.account.UsedBytes = current.used
		if finish_err = tx.Put( db.BucketDAVAccounts , encryption.Uint64ToBytes( current.id ) , current.account ); finish_err != nil { return }
		rev := max( current.rev , current.max_rev )
		if rev > 0 || current.purged > 0 {
			finish_err = tx.Put( db.BucketLibraryMeta , encryption.Uint64ToBytes( current.id ) , &libraryMeta{ Rev: rev , PurgedRev: current.purged } )
		}
		return
	}

	record := &davTransferRecord{}
	for in.Next( record ) {
		if record.Kind == davLineLibrary {
			if err = finish(); err != nil { return }
			current , err = startDAVLibrary( tx , user , record , &owned , labels , seen , limit , root , ids , options , &report )
			if err != nil { return }
			continue
		}
		if current == nil || record.Library != current.source {
			err = BadBundle( fmt.Sprintf( "a %s line comes before the line of its library" , record.Kind ) )
			return
		}
		if err = importDAVLine( tx , current , record , state , options ); err != nil { return }
	}
	if in.Err() != nil { return }
	err = finish()
	return
}

// startDAVLibrary reads a "library" line and, unless the clash rule leaves
// it out, makes the library.
func startDAVLibrary( tx *db.Tx , user *User , record *davTransferRecord , owned *[]*DAVAccount , labels map[ string ]bool , seen map[ uint64 ]bool , limit int , root string , ids *IDMap , options CopyOptions , report *PartReport ) ( current *davImporting , err error ) {
	details := record.Account
	switch {
	case details == nil || record.Library == 0:
		err = BadBundle( "a library line has no account" )
	case seen[ record.Library ]:
		err = BadBundle( fmt.Sprintf( "library %d is in it twice" , record.Library ) )
	case ValidDAVName( details.Name ) != nil:
		err = BadBundle( fmt.Sprintf( "library %d has the WebDAV name %q, which is not one" , record.Library , details.Name ) )
	case len( []rune( strings.TrimSpace( details.Label ) ) ) > davLabelMax:
		err = BadBundle( fmt.Sprintf( "library %d has a label over %d characters" , record.Library , davLabelMax ) )
	case details.QuotaBytes != nil && *details.QuotaBytes < 0:
		err = BadBundle( fmt.Sprintf( "library %d has a negative quota" , record.Library ) )
	}
	if err != nil { return }
	seen[ record.Library ] = true
	current = &davImporting{
		source: record.Library , attachments: map[ string ]bool{} , records: map[ string ]bool{} , revs: map[ uint64 ]bool{} ,
		files: map[ string ]bool{} , dirs: map[ string ]bool{} , rev: details.Rev , purged: details.PurgedRev ,
	}
	label := strings.TrimSpace( details.Label )
	if label != "" && labels[ nameKey( label ) ] {
		report.Clash( label )
		if options.OnNameClash == ClashSkip {
			report.Skipped++
			current.skip = true
			return
		}
		label = options.SuffixedName( label , davLabelMax , func( name string ) bool { return labels[ nameKey( name ) ] } )
	}
	if limit > 0 && len( *owned ) >= limit {
		err = &Refusal{ Status: 409 , Code: "conflict" , Message: fmt.Sprintf( "the account may have at most %d WebDAV libraries, and the bundle holds more than fit" , limit ) }
		return
	}
	library_id := user.ID
	if len( *owned ) > 0 || davFolderInUse( filepath.Join( root , strconv.FormatUint( user.ID , 10 ) ) ) {
		if library_id , err = tx.NextSequence( db.BucketUsers ); err != nil { return }
	}
	name , err := freeDAVNameTx( tx , details.Name )
	if err != nil { return }
	account , _ , err := claimTx( tx , user.ID , library_id , name , details.Enabled , true , true )
	if err != nil { return }
	account.Label = label
	account.QuotaBytes = details.QuotaBytes
	if details.CreatedAt != nil && details.CreatedAt.After( time.Now() ) == false { account.CreatedAt = details.CreatedAt.UTC() }
	current.id , current.account = library_id , account
	if options.DryRun == false {
		current.target = filepath.Join( root , strconv.FormatUint( library_id , 10 ) )
		if err = os.MkdirAll( filepath.Join( current.target , "zotero" ) , 0o700 ); err != nil { return }
		target := current.target
		options.Undo( func() { os.RemoveAll( target ) } )
	}
	*owned = append( *owned , account )
	if label != "" { labels[ nameKey( label ) ] = true }
	ids.SetID( "webdav_libraries" , record.Library , library_id )
	report.Copied++
	return
}

// importDAVLine reads one line of the current library that is not its
// "library" line. A line is checked whether or not the library is taken.
func importDAVLine( tx *db.Tx , current *davImporting , record *davTransferRecord , state *transferImport , options CopyOptions ) ( err error ) {
	switch record.Kind {
	case davLineAttachment:
		row := record.Attachment
		switch {
		case row == nil || ZoteroKeyPattern.MatchString( row.Key ) == false:
			err = BadBundle( "an attachment row has no Zotero key" )
		case current.attachments[ row.Key ]:
			err = BadBundle( fmt.Sprintf( "attachment %s is in a library twice" , row.Key ) )
		case row.MD5 != "" && md5Pattern.MatchString( row.MD5 ) == false , row.MTime < 0 , row.ZipSize < 0:
			err = BadBundle( fmt.Sprintf( "attachment %s has a bad checksum, time or size" , row.Key ) )
		}
		if err != nil { return }
		current.attachments[ row.Key ] = true
		if current.skip == false { err = tx.Put( db.BucketDAVAttachments , attachmentKey( current.id , row.Key ) , row ) }
	case davLineRecord:
		err = importDAVMetadata( tx , current , record.Record )
	case davLineDir:
		if rel_err := davCleanRel( record.Path ); rel_err != nil {
			err = BadBundle( fmt.Sprintf( "folder %q: %s" , record.Path , rel_err ) )
			return
		}
		if err = current.addDir( record.Path ); err != nil { return }
		if current.skip == false && options.DryRun == false { err = os.MkdirAll( filepath.Join( current.target , filepath.FromSlash( record.Path ) ) , 0o700 ) }
	case davLineFile:
		err = importDAVFile( current , record , state , options )
	default:
		err = BadBundle( fmt.Sprintf( "a line of kind %q is not one this app reads" , record.Kind ) )
	}
	return
}

// importDAVMetadata checks and stores one item, collection or tombstone, and
// its entry in the change index.
func importDAVMetadata( tx *db.Tx , current *davImporting , record *LibraryRecord ) ( err error ) {
	if record == nil || ValidLibraryKind( record.Kind ) == false || ZoteroKeyPattern.MatchString( record.Key ) == false {
		err = BadBundle( "a library record has no kind or no Zotero key" )
		return
	}
	identity := record.Kind + "/" + record.Key
	switch {
	case current.records[ identity ]:
		err = BadBundle( fmt.Sprintf( "%s is in a library twice" , identity ) )
	case record.Rev == 0 || current.revs[ record.Rev ]:
		err = BadBundle( fmt.Sprintf( "%s has no change number, or one another record has" , identity ) )
	case record.Version < 0:
		err = BadBundle( fmt.Sprintf( "%s has a negative version" , identity ) )
	}
	if err != nil { return }
	made := &LibraryRecord{ Kind: record.Kind , Key: record.Key , Version: record.Version , Rev: record.Rev , UpdatedAt: record.UpdatedAt , Deleted: record.Deleted }
	if record.Deleted == false {
		if data_err := ValidLibraryData( record.Key , record.Data ); data_err != nil {
			err = BadBundle( fmt.Sprintf( "%s: %s" , identity , data_err ) )
			return
		}
		made.Data = record.Data
		made.describe()
	}
	current.records[ identity ] = true
	current.revs[ record.Rev ] = true
	current.max_rev = max( current.max_rev , record.Rev )
	if current.skip { return }
	if err = tx.Put( db.BucketLibrary , libraryRecordKey( current.id , made.Kind , made.Key ) , made ); err != nil { return }
	err = tx.Put( db.BucketLibraryRevs , libraryRevKey( current.id , made.Rev ) , &libraryRevEntry{ Kind: made.Kind , Key: made.Key } )
	return
}

// importDAVFile claims the staged bytes a "file" line names and, unless the
// library is left out or it is a dry run, puts them in the library's folder.
func importDAVFile( current *davImporting , record *davTransferRecord , state *transferImport , options CopyOptions ) ( err error ) {
	if rel_err := davCleanRel( record.Path ); rel_err != nil {
		err = BadBundle( fmt.Sprintf( "file %q: %s" , record.Path , rel_err ) )
		return
	}
	staged := state.staged[ record.FileID ]
	switch {
	case staged == nil:
		err = BadBundle( fmt.Sprintf( "files/%s, which %q names, is not in the bundle" , record.FileID , record.Path ) )
	case staged.claimed:
		err = BadBundle( fmt.Sprintf( "two file lines name files/%s" , record.FileID ) )
	case staged.size != record.Size:
		err = BadBundle( fmt.Sprintf( "files/%s is %d bytes and its line says %d" , record.FileID , staged.size , record.Size ) )
	}
	if err != nil { return }
	staged.claimed = true
	if err = current.addFile( record.Path ); err != nil { return }
	if current.skip { return }
	if options.DryRun {
		current.used += staged.size
		return
	}
	final := filepath.Join( current.target , filepath.FromSlash( record.Path ) )
	if err = os.MkdirAll( filepath.Dir( final ) , 0o700 ); err != nil { return }
	if _ , stat_err := os.Lstat( final ); stat_err == nil {
		err = BadBundle( fmt.Sprintf( "%q is in a library twice" , record.Path ) )
		return
	}
	source := davStagedPath( state.store , staged.id )
	if rename_err := os.Rename( source , final ); rename_err != nil {
		// Another filesystem than uploads/: copy, then drop the staged one.
		if err = copyDAVFile( source , final ); err != nil { return }
		os.Remove( source )
	}
	staged.kept = true
	when := time.Unix( 0 , record.MTime )
	if record.MTime <= 0 { when = time.Now() }
	if err = os.Chtimes( final , time.Now() , when ); err != nil { return }
	if info , stat_err := os.Stat( final ); stat_err == nil { current.used += info.Size() }
	return
}

// leftDAVLibraries removes user's libraries when the account moved away
// (AUTH-89): each one's records, with its app passwords, in the delete's
// transaction, and once it has committed its folder and its trash, so a
// rollback leaves both.
func leftDAVLibraries( tx *db.Tx , user *User ) ( err error ) {
	owned , err := librariesOfTx( tx , user.ID )
	if err != nil { return }
	gone := []string{}
	for _ , account := range owned {
		gone = append( gone , strconv.FormatUint( account.ID , 10 ) )
		if err = deleteLibraryTx( tx , account ); err != nil { return }
	}
	store := tx.Store()
	tx.OnCommit( func() {
		for _ , id := range gone {
			for _ , parent := range []string{ config.WebDAVDirName , config.WebDAVTrashDirName } {
				if remove_err := os.RemoveAll( filepath.Join( store.Dir() , parent , id ) ); remove_err != nil {
					log.Printf( "[webdav] the files of library %s, whose account moved away: %v" , id , remove_err )
				}
			}
		}
	} )
	return
}

// libraryOpenRecord is the library_open part's one line.
type libraryOpenRecord struct {
	LibraryOpen string `json:"library_open"`
}

func exportLibraryOpen( tx *db.Tx , user *User , out *PartWriter ) ( err error ) {
	if user.LibraryOpen == "" { return }
	err = out.Write( libraryOpenRecord{ LibraryOpen: user.LibraryOpen } )
	return
}

// importLibraryOpen gives user the bundle's choice only when user has made
// none, as a copy does.
func importLibraryOpen( tx *db.Tx , user *User , in *PartReader , ids *IDMap , options CopyOptions ) ( report PartReport , err error ) {
	record := &libraryOpenRecord{}
	for in.Next( record ) {
		// A bundle is checked whether or not this account takes the line.
		if record.LibraryOpen != LibraryOpenTab && record.LibraryOpen != LibraryOpenDownload {
			err = BadBundle( "library_open: not a way to open a file" )
			return
		}
		if user.LibraryOpen != "" {
			report.Skipped++
			continue
		}
		user.LibraryOpen = record.LibraryOpen
		report.Copied++
		if err = tx.Put( db.BucketUsers , encryption.Uint64ToBytes( user.ID ) , user ); err != nil { return }
	}
	return
}

// leftLibraryOpen clears user's choice when the account moved away
// (AUTH-89). It lives in the account's record, which the delete removes.
func leftLibraryOpen( tx *db.Tx , user *User ) ( err error ) {
	user.LibraryOpen = ""
	err = tx.Put( db.BucketUsers , encryption.Uint64ToBytes( user.ID ) , user )
	return
}
