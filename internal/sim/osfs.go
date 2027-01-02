package sim

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// OSFS is the real FS: plain files in one directory, through the os package. Its
// Sync is (*os.File).Sync, which is F_FULLFSYNC on macOS and fsync on Linux.
type OSFS struct {
	dir string
}

// osFile is an open OSFS file, opened read-write in append mode.
type osFile struct {
	f    *os.File
	name string
}

var (
	_ FS   = (*OSFS)(nil)
	_ File = (*osFile)(nil)
)

// NewOSFS returns an OSFS rooted at dir, which must be an existing directory. A
// missing path fails with fs.ErrNotExist, a path that is not a directory with
// fs.ErrInvalid.
func NewOSFS(dir string) (*OSFS, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &fs.PathError{Op: "newosfs", Path: dir, Err: fs.ErrInvalid}
	}
	return &OSFS{dir: dir}, nil
}

// path checks name and returns its path inside the root directory.
func (o *OSFS) path(op, name string) (string, error) {
	if err := checkName(op, name); err != nil {
		return "", err
	}
	return filepath.Join(o.dir, name), nil
}

// Create creates a new, empty file with mode 0600. It fails with fs.ErrExist if
// name exists (O_EXCL), so an existing WAL segment is never truncated.
func (o *OSFS) Create(name string) (File, error) {
	p, err := o.path("create", name)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &osFile{f: f, name: name}, nil
}

// Open opens an existing file. It fails with fs.ErrNotExist if name is missing.
func (o *OSFS) Open(name string) (File, error) {
	p, err := o.path("open", name)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return nil, err
	}
	return &osFile{f: f, name: name}, nil
}

// Remove removes name; an open File keeps working, as with POSIX unlink. It fails
// with fs.ErrNotExist if name is missing.
func (o *OSFS) Remove(name string) error {
	p, err := o.path("remove", name)
	if err != nil {
		return err
	}
	return os.Remove(p)
}

// Rename gives the file from the name to, replacing the file that had it.
func (o *OSFS) Rename(from, to string) error {
	oldPath, err := o.path("rename", from)
	if err != nil {
		return err
	}
	newPath, err := o.path("rename", to)
	if err != nil {
		return err
	}
	return os.Rename(oldPath, newPath)
}

// SyncDir syncs the root directory, which makes earlier creates, removes and renames
// durable.
func (o *OSFS) SyncDir() error {
	d, err := os.Open(o.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// List returns the names of the regular files in the root directory, sorted;
// subdirectories and other entries are skipped. A missing root is an error, never
// an empty list, so a lost directory never looks like an empty log.
func (o *OSFS) List() ([]string, error) {
	entries, err := os.ReadDir(o.dir) // sorted by name
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// Lock locks the root directory itself with flock, so there is no extra file. The system
// releases it when the process ends, also after kill -9.
func (o *OSFS) Lock() (io.Closer, error) {
	d, err := os.Open(o.dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrLocked
		}
		return nil, errors.Join(&fs.PathError{Op: "lock", Path: o.dir, Err: err}, d.Close())
	}
	return d, nil
}

// Write appends p at the end of the file.
func (f *osFile) Write(p []byte) (int, error) {
	return f.f.Write(p)
}

// ReadAt reads len(p) bytes at offset off; it returns io.EOF when it reads fewer.
// A negative offset fails with fs.ErrInvalid.
func (f *osFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &fs.PathError{Op: "read", Path: f.name, Err: fs.ErrInvalid}
	}
	return f.f.ReadAt(p, off)
}

// Sync makes the file's bytes and size durable.
func (f *osFile) Sync() error {
	return f.f.Sync()
}

// Rewrite writes the file's bytes again in place (see File). It opens the file a
// second time, because Go refuses WriteAt in append mode, so the name must still
// refer to this file.
func (f *osFile) Rewrite() error {
	size, err := f.Size()
	if err != nil {
		return err
	}
	w, err := os.OpenFile(f.f.Name(), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.NewOffsetWriter(w, 0), io.NewSectionReader(f.f, 0, size))
	return errors.Join(err, w.Close())
}

// Size returns the file size as reads see it.
func (f *osFile) Size() (int64, error) {
	info, err := f.f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Truncate shrinks the file to size bytes. It fails with fs.ErrInvalid if size is
// negative or larger than the file; it is not durable until Sync.
func (f *osFile) Truncate(size int64) error {
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: f.name, Err: fs.ErrInvalid}
	}
	cur, err := f.Size()
	if err != nil {
		return err
	}
	if size > cur {
		return &fs.PathError{Op: "truncate", Path: f.name, Err: fs.ErrInvalid}
	}
	return f.f.Truncate(size)
}

// Close closes the file; later calls on it fail with fs.ErrClosed.
func (f *osFile) Close() error {
	return f.f.Close()
}
