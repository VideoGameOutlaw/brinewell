package vfs

import (
	"errors"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
)

// ErrCrashed is returned by every operation after the simulated crash.
var ErrCrashed = errors.New("vfs: simulated crash")

// CrashMode says what happens to bytes written but not yet synced.
type CrashMode int

// Crash modes.
const (
	KeepUnsynced    CrashMode = iota // every byte written survives (torn at the crash point)
	DropUnsynced                     // only synced bytes survive
	GarbageUnsynced                  // unsynced bytes survive but the last 8 of each file are scrambled
)

type memFile struct {
	data   []byte
	synced int
}

// Mem is an in-memory filesystem. With a budget set, it "loses power"
// once that many units of work have been done: each byte written is one
// unit and each metadata operation (create, rename, remove, truncate) is
// one unit. The write that crosses the budget is applied partially, which
// models a torn write. Metadata operations are atomic and durable.
type Mem struct {
	mu      sync.Mutex
	files   map[string]*memFile
	dirs    map[string]bool
	budget  int64 // remaining units; negative means unlimited
	used    int64
	crashed bool
}

// NewMem returns an empty filesystem with no crash budget.
func NewMem() *Mem {
	return &Mem{files: map[string]*memFile{}, dirs: map[string]bool{".": true, "/": true}, budget: -1}
}

// SetBudget arms the crash after n more units of work.
func (m *Mem) SetBudget(n int64) {
	m.mu.Lock()
	m.budget = n
	m.mu.Unlock()
}

// Used returns the units of work done so far.
func (m *Mem) Used() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}

// AfterCrash returns the disk as a reboot would find it.
func (m *Mem) AfterCrash(mode CrashMode) *Mem {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := NewMem()
	for d := range m.dirs {
		out.dirs[d] = true
	}
	for name, f := range m.files {
		keep := len(f.data)
		if mode == DropUnsynced {
			keep = f.synced
		}
		data := append([]byte(nil), f.data[:keep]...)
		if mode == GarbageUnsynced {
			for i := len(data) - 1; i >= f.synced && i >= len(data)-8; i-- {
				data[i] ^= 0x5a + byte(i)
			}
		}
		out.files[name] = &memFile{data: data, synced: len(data)}
	}
	return out
}

// spend charges n units and returns how many may be applied.
func (m *Mem) spend(n int) (int, error) {
	if m.crashed {
		return 0, ErrCrashed
	}
	if m.budget < 0 {
		m.used += int64(n)
		return n, nil
	}
	if int64(n) <= m.budget {
		m.budget -= int64(n)
		m.used += int64(n)
		return n, nil
	}
	ok := int(m.budget)
	m.used += m.budget
	m.budget = 0
	m.crashed = true
	return ok, ErrCrashed
}

func clean(name string) string { return path.Clean(name) }

// MkdirAll creates a directory.
func (m *Mem) MkdirAll(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.crashed {
		return ErrCrashed
	}
	for d := clean(dir); ; d = path.Dir(d) {
		m.dirs[d] = true
		if d == "." || d == "/" {
			return nil
		}
	}
}

func (m *Mem) open(name string, truncate bool) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.spend(1); err != nil {
		return nil, err
	}
	name = clean(name)
	if !m.dirs[path.Dir(name)] {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	f := m.files[name]
	if f == nil || truncate {
		f = &memFile{}
		m.files[name] = f
	}
	return &memHandle{m: m, f: f}, nil
}

// Create creates or truncates a file.
func (m *Mem) Create(name string) (File, error) { return m.open(name, true) }

// OpenAppend opens a file for appending.
func (m *Mem) OpenAppend(name string) (File, error) { return m.open(name, false) }

// ReadFile returns a copy of a file's bytes.
func (m *Mem) ReadFile(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.files[clean(name)]
	if f == nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return append([]byte(nil), f.data...), nil
}

// Truncate shortens a file.
func (m *Mem) Truncate(name string, size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.spend(1); err != nil {
		return err
	}
	f := m.files[clean(name)]
	if f == nil {
		return &fs.PathError{Op: "truncate", Path: name, Err: fs.ErrNotExist}
	}
	if int(size) < len(f.data) {
		f.data = f.data[:size]
	}
	if f.synced > len(f.data) {
		f.synced = len(f.data)
	}
	return nil
}

// Rename moves a file or a directory tree atomically.
func (m *Mem) Rename(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.spend(1); err != nil {
		return err
	}
	oldname, newname = clean(oldname), clean(newname)
	if f := m.files[oldname]; f != nil {
		delete(m.files, oldname)
		m.files[newname] = f
		return nil
	}
	if !m.dirs[oldname] {
		return &fs.PathError{Op: "rename", Path: oldname, Err: fs.ErrNotExist}
	}
	m.removeLocked(newname)
	prefix := oldname + "/"
	for d := range m.dirs {
		if d == oldname || strings.HasPrefix(d, prefix) {
			delete(m.dirs, d)
			m.dirs[newname+strings.TrimPrefix(d, oldname)] = true
		}
	}
	for n, f := range m.files {
		if strings.HasPrefix(n, prefix) {
			delete(m.files, n)
			m.files[newname+"/"+strings.TrimPrefix(n, prefix)] = f
		}
	}
	return nil
}

func (m *Mem) removeLocked(name string) {
	prefix := name + "/"
	delete(m.files, name)
	delete(m.dirs, name)
	for n := range m.files {
		if strings.HasPrefix(n, prefix) {
			delete(m.files, n)
		}
	}
	for d := range m.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(m.dirs, d)
		}
	}
}

// RemoveAll removes a file or tree.
func (m *Mem) RemoveAll(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.spend(1); err != nil {
		return err
	}
	m.removeLocked(clean(name))
	return nil
}

// ReadDir lists the entries directly inside dir.
func (m *Mem) ReadDir(dir string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir = clean(dir)
	if !m.dirs[dir] {
		return nil, &fs.PathError{Op: "readdir", Path: dir, Err: fs.ErrNotExist}
	}
	seen := map[string]bool{}
	for n := range m.files {
		if path.Dir(n) == dir {
			seen[path.Base(n)] = true
		}
	}
	for d := range m.dirs {
		if d != dir && path.Dir(d) == dir {
			seen[path.Base(d)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

type memHandle struct {
	m *Mem
	f *memFile
}

func (h *memHandle) Write(p []byte) (int, error) {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	n, err := h.m.spend(len(p))
	h.f.data = append(h.f.data, p[:n]...)
	return n, err
}

func (h *memHandle) Sync() error {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.crashed {
		return ErrCrashed
	}
	h.f.synced = len(h.f.data)
	return nil
}

func (h *memHandle) Close() error { return nil }
