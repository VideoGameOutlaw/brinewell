// Package vfs is the small filesystem interface the storage engine writes
// through, with an operating-system implementation and an in-memory one
// that can simulate a crash at any byte.
package vfs

import (
	"os"
	"path/filepath"
	"sort"
)

// File is a file opened for writing.
type File interface {
	Write(p []byte) (int, error)
	Sync() error
	Close() error
}

// FS is everything the engine needs from a filesystem. Paths use "/".
type FS interface {
	MkdirAll(dir string) error
	Create(name string) (File, error)     // create or truncate
	OpenAppend(name string) (File, error) // create if missing
	ReadFile(name string) ([]byte, error)
	Truncate(name string, size int64) error
	Rename(oldname, newname string) error
	RemoveAll(name string) error
	ReadDir(dir string) ([]string, error) // sorted entry names
}

// WriteFileSync writes data to name and syncs it before returning.
func WriteFileSync(fs FS, name string, data []byte) error {
	f, err := fs.Create(name)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// OS is the real filesystem.
type OS struct{}

// MkdirAll creates a directory and its parents.
func (OS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }

// Create creates or truncates a file.
func (OS) Create(name string) (File, error) { return os.Create(name) }

// OpenAppend opens a file for appending, creating it if needed.
func (OS) OpenAppend(name string) (File, error) {
	return os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
}

// ReadFile reads a whole file.
func (OS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

// Truncate shortens a file.
func (OS) Truncate(name string, size int64) error { return os.Truncate(name, size) }

// Rename renames atomically and syncs the parent directory.
func (OS) Rename(oldname, newname string) error {
	if err := os.Rename(oldname, newname); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(newname)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// RemoveAll removes a file or directory tree.
func (OS) RemoveAll(name string) error { return os.RemoveAll(name) }

// ReadDir lists a directory, sorted.
func (OS) ReadDir(dir string) ([]string, error) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}
