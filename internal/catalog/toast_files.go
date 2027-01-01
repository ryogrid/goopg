package catalog

import "sync"

// Logical decoding sees only the files of a change. To tell the chunks of a
// TOAST relation from other rows, and to find the chunks a row points to, it
// needs the file of each table's TOAST relation, which PostgreSQL's
// ReorderBufferToastReplace reads from the relation's reltoastrelid. A TOAST
// relation with its own OID (every table goopg creates now, and one of a
// PostgreSQL server) has a file that is not the table's file plus
// toastRelidOffset; NoteToastFile records it. M0150-0088.
//
// Entries are never removed: WAL written before a DROP or a rewrite may still
// be decoded, and file numbers come from the OID counter, so one is not used
// again for a different relation.
var (
	toastFileOf  sync.Map // toastFileKey(main file) -> uint32 (TOAST file)
	toastFileSet sync.Map // toastFileKey(TOAST file) -> struct{}
)

type toastFileKey struct{ db, file uint32 }

// NoteToastFile records that the TOAST relation of the table stored in file
// mainFile of database db is stored in file toastFile.
func NoteToastFile(db, mainFile, toastFile uint32) {
	if toastFile == 0 || toastFile == ToastRelOID(mainFile) {
		return
	}
	toastFileOf.Store(toastFileKey{db, mainFile}, toastFile)
	toastFileSet.Store(toastFileKey{db, toastFile}, struct{}{})
}

// ToastFileOf is the file of the TOAST relation of the table stored in file
// mainFile of database db.
func ToastFileOf(db, mainFile uint32) uint32 {
	if v, ok := toastFileOf.Load(toastFileKey{db, mainFile}); ok {
		return v.(uint32)
	}
	return ToastRelOID(mainFile)
}

// IsToastFile reports whether file of database db holds a TOAST relation.
func IsToastFile(db, file uint32) bool {
	if IsToastRelOID(file) {
		return true
	}
	_, ok := toastFileSet.Load(toastFileKey{db, file})
	return ok
}
