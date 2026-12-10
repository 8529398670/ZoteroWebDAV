package models

import (
	sync "sync"
	time "time"

	db "zoterowebdav/server/db"
)

// Waiting for a library to change, so a client can hold one request open
// (GET /api/library/changes?wait=) instead of asking every few seconds.
//
// Two things change: the records (items and collections, each write a new
// rev) and the attachment index (a .zip or .prop landing or going over
// WebDAV, which has no rev). The second is counted here as a files stamp:
// a number that moves on every change to one library's index. It lives in
// memory and starts at the process's start time, so a restart moves it too,
// and a client that sees it move asks for the attachments changed since.
//
// Library ids repeat across instances, so everything here is keyed by the
// instance (db.Store.Scope) and the library id together: a change in one
// instance never wakes, or moves the stamp of, a library in another.

type libraryWatch struct {
	mutex   sync.Mutex
	waiters map[ScopedID][]chan struct{}
	files   map[ScopedID]int64
	boot    int64
}

var watch = &libraryWatch{ waiters: map[ScopedID][]chan struct{}{} , files: map[ScopedID]int64{} , boot: time.Now().UnixMicro() }

func watchKey( store *db.Store , library_id uint64 ) ( key ScopedID ) {
	key = ScopedID{ Scope: store.Scope() , ID: library_id }
	return
}

// libraryChanged wakes everyone waiting on library_id in store's instance.
// files says the attachment index changed.
func libraryChanged( store *db.Store , library_id uint64 , files bool ) {
	key := watchKey( store , library_id )
	watch.mutex.Lock()
	defer watch.mutex.Unlock()
	if files {
		next := time.Now().UnixMicro()
		if previous := watch.stampLocked( key ); next <= previous { next = previous + 1 }
		watch.files[ key ] = next
	}
	for _ , waiter := range watch.waiters[ key ] { close( waiter ) }
	delete( watch.waiters , key )
}

func ( watch *libraryWatch ) stampLocked( key ScopedID ) ( stamp int64 ) {
	stamp , found := watch.files[ key ]
	if found == false { stamp = watch.boot }
	return
}

// LibraryFilesStamp is library_id's files stamp now, in store's instance.
func LibraryFilesStamp( store *db.Store , library_id uint64 ) ( stamp int64 ) {
	key := watchKey( store , library_id )
	watch.mutex.Lock()
	defer watch.mutex.Unlock()
	stamp = watch.stampLocked( key )
	return
}

// WatchLibrary is a channel closed at library_id's next change, in store's
// instance. Take it before looking at the library, so a change between the
// look and the wait is not missed.
func WatchLibrary( store *db.Store , library_id uint64 ) ( changed <-chan struct{} ) {
	key := watchKey( store , library_id )
	waiter := make( chan struct{} )
	watch.mutex.Lock()
	watch.waiters[ key ] = append( watch.waiters[ key ] , waiter )
	watch.mutex.Unlock()
	changed = waiter
	return
}

// UnwatchLibrary drops a channel WatchLibrary gave that timed out unused.
func UnwatchLibrary( store *db.Store , library_id uint64 , changed <-chan struct{} ) {
	key := watchKey( store , library_id )
	watch.mutex.Lock()
	defer watch.mutex.Unlock()
	kept := watch.waiters[ key ][ :0 ]
	for _ , waiter := range watch.waiters[ key ] {
		if ( <-chan struct{} )( waiter ) != changed { kept = append( kept , waiter ) }
	}
	if len( kept ) == 0 {
		delete( watch.waiters , key )
		return
	}
	watch.waiters[ key ] = kept
}
