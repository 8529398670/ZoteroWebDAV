package manage

import (
	errors "errors"
	flag "flag"
	fmt "fmt"
	strings "strings"

	config "zoterowebdav/server/config"
	control "zoterowebdav/server/control"
	dav "zoterowebdav/server/dav"
	db "zoterowebdav/server/db"
	instances "zoterowebdav/server/instances"
	models "zoterowebdav/server/models"
)

func ( b *controlBackend ) ListDAV() ( accounts []control.DAVAccountResponse , err error ) {
	accounts , err = b.client.ListDAV()
	return
}

func ( b *controlBackend ) SetDAVName( user_id uint64 , name string ) ( account control.DAVAccountResponse , err error ) {
	account , err = b.client.SetDAVName( user_id , name )
	return
}

func ( b *controlBackend ) CreateDAVPassword( user_id uint64 , library string , name string , days int ) ( password control.DAVPasswordResponse , err error ) {
	password , err = b.client.CreateDAVPassword( user_id , library , name , days )
	return
}

func ( b *controlBackend ) CreateDAVLibrary( user_id uint64 , name string , label string ) ( account control.DAVAccountResponse , err error ) {
	account , err = b.client.CreateDAVLibrary( user_id , name , label )
	return
}

func ( b *directBackend ) ListDAV() ( accounts []control.DAVAccountResponse , err error ) {
	accounts , err = control.ListDAV( b.store )
	return
}

func ( b *directBackend ) SetDAVName( user_id uint64 , name string ) ( account control.DAVAccountResponse , err error ) {
	account , err = control.SetDAVName( b.store , user_id , name , b.cfg.WebDAV.EnabledByDefault )
	return
}

func ( b *directBackend ) CreateDAVPassword( user_id uint64 , library string , name string , days int ) ( password control.DAVPasswordResponse , err error ) {
	password , err = control.CreateDAVPassword( b.store , user_id , library , name , days )
	return
}

func ( b *directBackend ) CreateDAVLibrary( user_id uint64 , name string , label string ) ( account control.DAVAccountResponse , err error ) {
	account , err = control.CreateDAVLibrary( b.store , user_id , name , label , b.cfg.WebDAV.EnabledByDefault , b.cfg.WebDAV.MaxLibraries )
	return
}

func commandDAVList( back backend ) ( err error ) {
	accounts , err := back.ListDAV()
	if err != nil { return }
	if len( accounts ) == 0 {
		fmt.Println( "no account has a WebDAV name yet" )
		return
	}
	fmt.Printf( "%-8s %-6s %-24s %-24s %-8s %12s %12s\n" , "LIBRARY" , "USER" , "ACCOUNT" , "WEBDAV NAME" , "ACCESS" , "USED MB" , "QUOTA" )
	for _ , account := range accounts {
		access := "on"
		if account.Enabled == false { access = "off" }
		quota := "default"
		if account.QuotaBytes != nil {
			quota = fmt.Sprintf( "%d GB" , *account.QuotaBytes / 1024 / 1024 / 1024 )
			if *account.QuotaBytes == 0 { quota = "none" }
		}
		fmt.Printf( "%-8d %-6d %-24s %-24s %-8s %12.1f %12s\n" , account.LibraryID , account.UserID , account.DisplayName , account.Name , access , float64( account.UsedBytes ) / 1024 / 1024 , quota )
	}
	return
}

func commandDAVSetName( back backend , cfg *config.Config , arguments []string ) ( err error ) {
	set := flag.NewFlagSet( "dav-set-name" , flag.ExitOnError )
	user_id := set.Uint64( "user-id" , 0 , "id of the account" )
	name := set.String( "name" , "" , "the WebDAV name: 2-32 lowercase letters, digits and -" )
	set.Parse( arguments )
	if *user_id == 0 || models.ValidDAVName( *name ) != nil {
		err = fmt.Errorf( "-user-id and a valid -name are required (%v)" , models.ErrDAVNameInvalid )
		return
	}
	account , err := back.SetDAVName( *user_id , *name )
	if err != nil { return }
	fmt.Printf( "#%d %q is %s at %s/%s/ (Zotero: enter %s/%s)\n" , account.UserID , account.DisplayName , account.Name , cfg.WebDAV.BaseURL() , account.Name , strings.TrimPrefix( strings.TrimPrefix( cfg.WebDAV.BaseURL() , "https://" ) , "http://" ) , account.Name )
	return
}

func commandDAVCreatePassword( back backend , cfg *config.Config , arguments []string ) ( err error ) {
	set := flag.NewFlagSet( "dav-create-password" , flag.ExitOnError )
	user_id := set.Uint64( "user-id" , 0 , "id of the account" )
	name := set.String( "name" , "" , "what will use it, e.g. \"Zotero laptop\"" )
	days := set.Int( "days" , 0 , "lifetime in days; 0 never expires" )
	library := set.String( "library" , "" , "the WebDAV name of the library it opens; empty is the account's first" )
	set.Parse( arguments )
	if *user_id == 0 || strings.TrimSpace( *name ) == "" {
		err = errors.New( "-user-id and -name are required" )
		return
	}
	password , err := back.CreateDAVPassword( *user_id , strings.TrimSpace( *library ) , strings.TrimSpace( *name ) , *days )
	if err != nil { return }
	fmt.Printf( "App password %q for WebDAV name %s (shown once, store it now):\n\n  user name: %s\n  password:  %s\n  address:   %s/%s\n\n" , password.Name , password.Username , password.Username , password.Credential , cfg.WebDAV.BaseURL() , password.Username )
	return
}

func commandDAVCreateLibrary( back backend , cfg *config.Config , arguments []string ) ( err error ) {
	set := flag.NewFlagSet( "dav-create-library" , flag.ExitOnError )
	user_id := set.Uint64( "user-id" , 0 , "id of the account that owns it" )
	name := set.String( "name" , "" , "its WebDAV name: 2-32 lowercase letters, digits and -" )
	label := set.String( "label" , "" , "what it is for, e.g. Work" )
	set.Parse( arguments )
	if *user_id == 0 || models.ValidDAVName( *name ) != nil {
		err = fmt.Errorf( "-user-id and a valid -name are required (%v)" , models.ErrDAVNameInvalid )
		return
	}
	account , err := back.CreateDAVLibrary( *user_id , *name , *label )
	if err != nil { return }
	fmt.Printf( "library #%d %s for #%d %q at %s/%s/ -- make it an app password with dav-create-password -library %s\n" , account.LibraryID , account.Name , account.UserID , account.DisplayName , cfg.WebDAV.BaseURL() , account.Name , account.Name )
	return
}

// commandDAVConvert rewrites every WebDAV file encrypted, or decrypted, in
// every active instance or the one --instance names, each with its own
// master key. It needs the server stopped: it holds the databases for the
// master keys, and a file must not be written while it is being rewritten.
func commandDAVConvert( cfg *config.Config , scope string , arguments []string ) ( err error ) {
	set := flag.NewFlagSet( "dav-convert" , flag.ExitOnError )
	to := set.String( "to" , "" , "encrypted or plain" )
	yes := set.Bool( "yes" , false , "really rewrite every file" )
	set.Parse( arguments )
	if *to != "encrypted" && *to != "plain" {
		err = errors.New( "-to must be encrypted or plain" )
		return
	}
	if *yes == false {
		err = errors.New( "this rewrites every WebDAV file -- add -yes to go ahead" )
		return
	}
	if scope == instances.ControlScope {
		err = errors.New( "WebDAV files live in instances: name one with --instance <id>, or leave it out for all of them" )
		return
	}
	manager , err := instances.Open( cfg )
	if err != nil {
		if db.IsLocked( err ) { err = errors.New( "the server is running -- stop it first" ) }
		return
	}
	defer manager.Close()
	ids := []string{}
	for _ , instance := range manager.Active() {
		if scope == "" || scope == instance.IID { ids = append( ids , instance.IID ) }
	}
	if len( ids ) == 0 {
		err = fmt.Errorf( "no active instance %s" , scope )
		return
	}
	for _ , iid := range ids {
		store , release , acquire_err := manager.Acquire( iid )
		if acquire_err != nil {
			err = fmt.Errorf( "instance %s: %w" , iid , acquire_err )
			return
		}
		master , key_err := models.DAVMasterKey( store )
		if key_err != nil {
			release()
			err = fmt.Errorf( "instance %s: %w" , iid , key_err )
			return
		}
		result , convert_err := dav.Convert( dav.Dir( store ) , master , *to == "encrypted" )
		release()
		fmt.Printf( "instance %s: %d files rewritten as %s, %d already were\n" , iid , result.Converted , *to , result.Skipped )
		if convert_err != nil {
			err = fmt.Errorf( "instance %s: %w" , iid , convert_err )
			return
		}
	}
	if err == nil && ( *to == "encrypted" ) != cfg.WebDAV.EncryptAtRest {
		fmt.Printf( "note: webdav.encrypt_at_rest is %v, so new files will still be written %s\n" , cfg.WebDAV.EncryptAtRest , map[bool]string{ true: "encrypted" , false: "plain" }[ cfg.WebDAV.EncryptAtRest ] )
	}
	return
}
