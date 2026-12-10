package models

import (
	errors "errors"
	sync "sync"

	db "zoterowebdav/server/db"
	encryption "zoterowebdav/server/encryption"
)

// The WebDAV master key seals the key of every file WebDAV writes encrypted
// (webdav.encrypt_at_rest, see encryption.NewSegmentWriter). Each instance
// has its own: random, made the first time it is needed, and kept in the
// instance's database sealed by the PurposeWebDAV subkey of that database's
// root (db.Store.Root: the instance's own root key, never secret.key itself)
// -- sealed on its own, so it is not readable even with
// server.encrypt_at_rest off, and RekeyRecord (rekeyFields) moves it with
// the rest of the database: into an instance, to a new secret.key, or back
// from a backup. No file is rewritten when the key it is sealed under
// changes.
//
// The cost: an encrypted file cannot be read without its instance's
// database, so back the database up with the files.

const davMasterRecord = "master"

type davKeyRecord struct {
	SealedKey string `json:"sealed_key"`
}

// davMasterEntry is each scope's master key once read. An entry belongs to
// one open database: a store opened again (after it was closed for being
// idle, or put back by a restore) reads its key again.
type davMasterEntry struct {
	store *db.Store
	key   string
}

var davMaster struct {
	mu   sync.Mutex
	keys map[string]davMasterEntry
}

// DAVMasterKey is store's WebDAV master key, as hex, made on first use.
func DAVMasterKey( store *db.Store ) ( key_hex string , err error ) {
	davMaster.mu.Lock()
	defer davMaster.mu.Unlock()
	if davMaster.keys == nil { davMaster.keys = map[string]davMasterEntry{} }
	if cached , ok := davMaster.keys[ store.Scope() ]; ok && cached.store == store {
		key_hex = cached.key
		return
	}
	seal := encryption.SubKey( store.Root() , encryption.PurposeWebDAV )
	err = store.Write( func( tx *db.Tx ) ( tx_err error ) {
		record := &davKeyRecord{}
		tx_err = tx.Get( db.BucketDAVKeys , []byte( davMasterRecord ) , record )
		switch {
		case tx_err == nil:
			key_hex , tx_err = encryption.ChaChaDecryptBase64String( seal , record.SealedKey )
		case errors.Is( tx_err , db.ErrNotFound ):
			key_hex = encryption.GenerateKeyHex()
			if record.SealedKey , tx_err = encryption.ChaChaEncryptString( seal , key_hex ); tx_err != nil { return }
			tx_err = tx.Put( db.BucketDAVKeys , []byte( davMasterRecord ) , record )
		}
		return
	} )
	if err != nil {
		key_hex = ""
		return
	}
	davMaster.keys[ store.Scope() ] = davMasterEntry{ store: store , key: key_hex }
	return
}
