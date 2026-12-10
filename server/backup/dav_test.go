package backup

import (
	os "os"
	filepath "path/filepath"
	strings "strings"
	testing "testing"
	time "time"

	config "zoterowebdav/server/config"
	encryption "zoterowebdav/server/encryption"
	instances "zoterowebdav/server/instances"
)

func TestMain( m *testing.M ) {
	encryption.UseCheapBcryptForTests()
	os.Exit( m.Run() )
}

// A backup carries each instance's WebDAV files only when asked to. Restoring
// one that has them puts them back; restoring one without them leaves the
// files there now in place, and the trash too.
func TestBackupsCarryEachInstancesWebDAVFiles( t *testing.T ) {
	dir := t.TempDir()
	cfg := &config.Config{
		ProjectName:   "Test",
		AppDir:        dir,
		ConfigFile:    filepath.Join( dir , "config.yaml" ),
		DatabasePath:  filepath.Join( dir , config.DatabaseFileName ),
		SecretKey:     strings.Repeat( "ab" , 32 ),
		EncryptAtRest: true,
		Instances:     config.InstancesConfig{ MaxOpen: 4 },
		Backups:       config.BackupsConfig{ Dir: filepath.Join( dir , "backups" ) },
	}
	if err := os.WriteFile( cfg.ConfigFile , []byte( "server: {}\n" ) , 0o600 ); err != nil { t.Fatal( err ) }
	manager , err := instances.Open( cfg )
	if err != nil { t.Fatal( err ) }
	instance , err := manager.Create( "A" )
	if err != nil { t.Fatal( err ) }
	home := instances.Dir( cfg.AppDir , instance.IID )
	file := filepath.Join( home , config.WebDAVDirName , "2" , "zotero" , "ABCD2345.zip" )
	trashed := filepath.Join( home , config.WebDAVTrashDirName , "2" , "t1" , "old.pdf" )
	for _ , each := range []string{ file , trashed } {
		os.MkdirAll( filepath.Dir( each ) , 0o700 )
		if err = os.WriteFile( each , []byte( "backed up" ) , 0o600 ); err != nil { t.Fatal( err ) }
	}
	os.WriteFile( filepath.Join( filepath.Dir( file ) , davReserved + "upload-1" ) , []byte( "half" ) , 0o600 )

	with , err := Create( manager , cfg , Options{ Out: filepath.Join( dir , "with.tar.gz" ) , IncludeDAV: true } )
	if err != nil { t.Fatal( err ) }
	if with.Manifest.IncludesDAV == false || with.Manifest.DAVBytes != int64( len( "backed up" ) ) { t.Fatalf( "%+v" , with.Manifest ) }
	without , err := Create( manager , cfg , Options{ Out: filepath.Join( dir , "without.tar.gz" ) } )
	if err != nil { t.Fatal( err ) }
	if without.Manifest.IncludesDAV { t.Fatal( "WebDAV files went in unasked" ) }
	manager.Close()

	// Without the files: what is there now stays, trash and all.
	os.WriteFile( file , []byte( "changed since" ) , 0o600 )
	if _ , err = Restore( cfg , RestoreOptions{ From: without.Path } ); err != nil { t.Fatal( err ) }
	if raw , _ := os.ReadFile( file ); string( raw ) != "changed since" { t.Fatalf( "a backup without WebDAV files replaced them: %q" , raw ) }
	if _ , err = os.Stat( trashed ); err != nil { t.Fatal( "the WebDAV trash was left behind" ) }

	// With them: the backup's come back, never the upload in flight. A
	// minute on, so this restore's set-aside names differ from the last's.
	defer func( was func() time.Time ) { now = was }( now )
	later := time.Now().Add( time.Minute )
	now = func() time.Time { return later }
	if _ , err = Restore( cfg , RestoreOptions{ From: with.Path } ); err != nil { t.Fatal( err ) }
	if raw , _ := os.ReadFile( file ); string( raw ) != "backed up" { t.Fatalf( "the backup's WebDAV files did not come back: %q" , raw ) }
	if _ , err = os.Stat( filepath.Join( filepath.Dir( file ) , davReserved + "upload-1" ) ); os.IsNotExist( err ) == false { t.Fatal( "an upload in flight went into the backup" ) }
	if _ , err = os.Stat( trashed ); err != nil { t.Fatal( "the WebDAV trash was left behind" ) }
}
