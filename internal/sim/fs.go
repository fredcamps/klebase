package sim

import (
	"errors"
	"io"
)

// File is an open file in an FS. Write appends at the end of the file.
type File interface {
	io.Writer
	io.ReaderAt
	io.Closer

	// Sync makes every byte written so far durable. After an error the bytes stay
	// readable but are not durable; the caller must treat its log as poisoned.
	Sync() error

	// Rewrite writes the file's bytes again in place, so that the next Sync saves
	// them even if an earlier one failed: the OS may have marked them clean. It
	// changes neither content nor size.
	Rewrite() error

	// Size returns the file size as reads see it, synced or not.
	Size() (int64, error)

	// Truncate shrinks the file to size bytes; it fails with fs.ErrInvalid if size is
	// negative or larger than the file. Like a write, it is not durable until Sync.
	Truncate(size int64) error
}

// FS is a flat filesystem: names are plain file names in one directory (spec D3).
type FS interface {
	// Create creates a new, empty file. It fails with fs.ErrExist if name exists,
	// so an existing WAL segment is never silently truncated.
	Create(name string) (File, error)

	// Open opens an existing file. It fails with fs.ErrNotExist if name is missing.
	Open(name string) (File, error)

	// Remove removes name. It fails with fs.ErrNotExist if name is missing. As with
	// POSIX unlink it removes only the name: an open File keeps working.
	Remove(name string) error

	// Rename gives the file from the name to, and replaces the file that had it. It
	// fails with fs.ErrNotExist if from is missing. An open File keeps working. It does
	// not Sync the file's data.
	Rename(from, to string) error

	// SyncDir makes every earlier Create, Remove and Rename durable. Syncing a file's
	// data does not make its name durable: a new file can vanish, and a removed one
	// come back, in a power loss until SyncDir.
	SyncDir() error

	// List returns the names of the directory's regular files, sorted, as the
	// directory is now: every change shows at once, durable or not. The slice is the
	// caller's to change.
	List() ([]string, error)

	// Lock takes the directory for one process, until the returned lock is closed or the
	// process ends. It fails with ErrLocked if somebody else has it. It does not stop
	// programs that do not call Lock.
	Lock() (io.Closer, error)
}

// ErrLocked means that another process, or another part of this one, uses the directory.
var ErrLocked = errors.New("sim: directory is in use")

// ErrCrashed is returned by every method of a File that was open when its FS lost
// power or restarted (spec R17).
var ErrCrashed = errors.New("sim: file handle predates a crash")
