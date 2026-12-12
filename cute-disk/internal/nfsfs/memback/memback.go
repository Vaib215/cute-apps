// Package memback is an in-memory fsapi.Backend used to develop and test the NFS
// front end without the real filesystem core. It follows the fsapi contract:
// inode numbers are never 0 and never reused, errors are os.Err* / syscall errnos,
// and directory mtimes change whenever their entries do.
package memback

import (
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

type node struct {
	attr     fsapi.Attr
	data     []byte
	children map[string]fsapi.Ino // dirs only
	parent   fsapi.Ino
	name     string
}

// Backend is a goroutine-safe in-memory filesystem.
type Backend struct {
	mu    sync.Mutex
	nodes map[fsapi.Ino]*node
	next  fsapi.Ino
	used  uint64

	// Capacity is the byte limit reported by StatFS and enforced by WriteAt and
	// SetAttr (0 = 1 TiB, not enforced beyond that).
	Capacity uint64

	// Fsyncs counts Fsync calls (for tests).
	Fsyncs int
}

// New returns an empty filesystem holding only the root directory.
func New() *Backend {
	now := time.Now()
	b := &Backend{nodes: map[fsapi.Ino]*node{}, next: fsapi.RootIno + 1}
	b.nodes[fsapi.RootIno] = &node{
		attr: fsapi.Attr{
			Ino: fsapi.RootIno, Mode: os.ModeDir | 0o755, Nlink: 2,
			Mtime: now, Ctime: now, Atime: now,
		},
		children: map[string]fsapi.Ino{},
	}
	return b
}

// SetCapacity changes Capacity while the backend is in use.
func (b *Backend) SetCapacity(c uint64) {
	b.mu.Lock()
	b.Capacity = c
	b.mu.Unlock()
}

// Used returns the bytes currently stored.
func (b *Backend) Used() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

func (b *Backend) capacity() uint64 {
	if b.Capacity == 0 {
		return 1 << 40
	}
	return b.Capacity
}

func (b *Backend) get(ino fsapi.Ino) (*node, error) {
	n, ok := b.nodes[ino]
	if !ok {
		return nil, fmt.Errorf("memback: inode %d: %w", ino, os.ErrNotExist)
	}
	return n, nil
}

func (b *Backend) dir(ino fsapi.Ino) (*node, error) {
	n, err := b.get(ino)
	if err != nil {
		return nil, err
	}
	if !n.attr.IsDir() {
		return nil, fmt.Errorf("memback: inode %d: %w", ino, syscall.ENOTDIR)
	}
	return n, nil
}

func validName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 255 {
		return fmt.Errorf("memback: bad name %q: %w", name, os.ErrInvalid)
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == 0 {
			return fmt.Errorf("memback: bad name %q: %w", name, os.ErrInvalid)
		}
	}
	return nil
}

func (n *node) touch(t time.Time) { n.attr.Mtime, n.attr.Ctime = t, t }

func (b *Backend) GetAttr(ino fsapi.Ino) (fsapi.Attr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.get(ino)
	if err != nil {
		return fsapi.Attr{}, err
	}
	return n.attr, nil
}

func (b *Backend) Lookup(parent fsapi.Ino, name string) (fsapi.Attr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.dir(parent)
	if err != nil {
		return fsapi.Attr{}, err
	}
	ino, ok := d.children[name]
	if !ok {
		return fsapi.Attr{}, fmt.Errorf("memback: %q: %w", name, os.ErrNotExist)
	}
	return b.nodes[ino].attr, nil
}

func (b *Backend) ReadDir(dir fsapi.Ino) ([]fsapi.DirEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.dir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]fsapi.DirEntry, 0, len(d.children))
	for name, ino := range d.children {
		out = append(out, fsapi.DirEntry{Name: name, Attr: b.nodes[ino].attr})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *Backend) add(parent fsapi.Ino, name string, mode os.FileMode, target string) (fsapi.Attr, error) {
	if err := validName(name); err != nil {
		return fsapi.Attr{}, err
	}
	d, err := b.dir(parent)
	if err != nil {
		return fsapi.Attr{}, err
	}
	if _, ok := d.children[name]; ok {
		return fsapi.Attr{}, fmt.Errorf("memback: %q: %w", name, os.ErrExist)
	}
	now := time.Now()
	ino := b.next
	b.next++
	n := &node{
		attr:   fsapi.Attr{Ino: ino, Mode: mode, Nlink: 1, Mtime: now, Ctime: now, Atime: now, Target: target},
		parent: parent,
		name:   name,
	}
	if mode.IsDir() {
		n.children = map[string]fsapi.Ino{}
		n.attr.Nlink = 2
		d.attr.Nlink++
	}
	if target != "" {
		n.attr.Size = int64(len(target))
	}
	b.nodes[ino] = n
	d.children[name] = ino
	d.touch(now)
	return n.attr, nil
}

func (b *Backend) Create(parent fsapi.Ino, name string, mode os.FileMode) (fsapi.Attr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.add(parent, name, mode.Perm(), "")
}

func (b *Backend) Mkdir(parent fsapi.Ino, name string, mode os.FileMode) (fsapi.Attr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.add(parent, name, os.ModeDir|mode.Perm(), "")
}

func (b *Backend) Symlink(parent fsapi.Ino, name, target string) (fsapi.Attr, error) {
	if target == "" {
		return fsapi.Attr{}, fmt.Errorf("memback: empty symlink target: %w", os.ErrInvalid)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.add(parent, name, os.ModeSymlink|0o777, target)
}

// unlink drops child name from d; the caller has checked it is removable.
func (b *Backend) unlink(d *node, name string, now time.Time) {
	ino := d.children[name]
	n := b.nodes[ino]
	delete(d.children, name)
	delete(b.nodes, ino)
	if n.attr.IsDir() {
		d.attr.Nlink--
	}
	b.used -= uint64(len(n.data))
	d.touch(now)
}

func (b *Backend) Remove(parent fsapi.Ino, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, err := b.dir(parent)
	if err != nil {
		return err
	}
	ino, ok := d.children[name]
	if !ok {
		return fmt.Errorf("memback: %q: %w", name, os.ErrNotExist)
	}
	if n := b.nodes[ino]; n.attr.IsDir() && len(n.children) > 0 {
		return fmt.Errorf("memback: %q: %w", name, syscall.ENOTEMPTY)
	}
	b.unlink(d, name, time.Now())
	return nil
}

func (b *Backend) Rename(oldParent fsapi.Ino, oldName string, newParent fsapi.Ino, newName string) error {
	if err := validName(newName); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	od, err := b.dir(oldParent)
	if err != nil {
		return err
	}
	nd, err := b.dir(newParent)
	if err != nil {
		return err
	}
	ino, ok := od.children[oldName]
	if !ok {
		return fmt.Errorf("memback: %q: %w", oldName, os.ErrNotExist)
	}
	n := b.nodes[ino]
	if oldParent == newParent && oldName == newName {
		return nil
	}
	// A directory cannot move under itself.
	if n.attr.IsDir() {
		for p := newParent; ; p = b.nodes[p].parent {
			if p == ino {
				return fmt.Errorf("memback: rename into own subtree: %w", os.ErrInvalid)
			}
			if p == fsapi.RootIno {
				break
			}
		}
	}
	now := time.Now()
	if tino, ok := nd.children[newName]; ok {
		t := b.nodes[tino]
		switch {
		case n.attr.IsDir() && !t.attr.IsDir():
			return fmt.Errorf("memback: %q: %w", newName, syscall.ENOTDIR)
		case !n.attr.IsDir() && t.attr.IsDir():
			return fmt.Errorf("memback: %q: %w", newName, syscall.EISDIR)
		case t.attr.IsDir() && len(t.children) > 0:
			return fmt.Errorf("memback: %q: %w", newName, syscall.ENOTEMPTY)
		}
		b.unlink(nd, newName, now)
	}
	delete(od.children, oldName)
	nd.children[newName] = ino
	if n.attr.IsDir() && oldParent != newParent {
		od.attr.Nlink--
		nd.attr.Nlink++
	}
	n.parent, n.name = newParent, newName
	n.attr.Ctime = now
	od.touch(now)
	nd.touch(now)
	return nil
}

func (b *Backend) ReadAt(ino fsapi.Ino, p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.get(ino)
	if err != nil {
		return 0, err
	}
	if n.attr.IsDir() {
		return 0, syscall.EISDIR
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if off >= int64(len(n.data)) {
		return 0, io.EOF
	}
	c := copy(p, n.data[off:])
	if c < len(p) {
		return c, io.EOF
	}
	return c, nil
}

func (b *Backend) resize(n *node, size int64) error {
	cur := int64(len(n.data))
	if size > cur && b.used+uint64(size-cur) > b.capacity() {
		return fmt.Errorf("memback: %w", syscall.ENOSPC)
	}
	switch {
	case size < cur:
		clear(n.data[size:])
		n.data = n.data[:size]
	case size > cur:
		if int64(cap(n.data)) >= size {
			n.data = n.data[:size]
		} else {
			nd := make([]byte, size, max(size, 2*int64(cap(n.data))))
			copy(nd, n.data)
			n.data = nd
		}
	}
	b.used = b.used - uint64(cur) + uint64(size)
	n.attr.Size = size
	return nil
}

func (b *Backend) WriteAt(ino fsapi.Ino, p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.get(ino)
	if err != nil {
		return 0, err
	}
	if n.attr.IsDir() {
		return 0, syscall.EISDIR
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if end := off + int64(len(p)); end > int64(len(n.data)) {
		if err := b.resize(n, end); err != nil {
			return 0, err
		}
	}
	copy(n.data[off:], p)
	n.touch(time.Now())
	return len(p), nil
}

func (b *Backend) SetAttr(ino fsapi.Ino, s fsapi.SetAttr) (fsapi.Attr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.get(ino)
	if err != nil {
		return fsapi.Attr{}, err
	}
	now := time.Now()
	if s.Size != nil {
		if n.attr.IsDir() {
			return fsapi.Attr{}, syscall.EISDIR
		}
		if *s.Size < 0 {
			return fsapi.Attr{}, os.ErrInvalid
		}
		if err := b.resize(n, *s.Size); err != nil {
			return fsapi.Attr{}, err
		}
		n.attr.Mtime = now
	}
	if s.Mode != nil {
		n.attr.Mode = n.attr.Mode&os.ModeType | s.Mode.Perm()
	}
	if s.Mtime != nil {
		n.attr.Mtime = *s.Mtime
	}
	if s.Atime != nil {
		n.attr.Atime = *s.Atime
	}
	n.attr.Ctime = now
	return n.attr, nil
}

func (b *Backend) Fsync(ino fsapi.Ino) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.get(ino); err != nil {
		return err
	}
	b.Fsyncs++
	return nil
}

func (b *Backend) StatFS() (fsapi.FSStat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.capacity()
	return fsapi.FSStat{
		TotalBytes: c, FreeBytes: c - min(c, b.used),
		TotalFiles: 1 << 32, FreeFiles: 1<<32 - uint64(len(b.nodes)),
	}, nil
}

func (b *Backend) Path(ino fsapi.Ino) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var rev []string
	for ino != fsapi.RootIno {
		n, err := b.get(ino)
		if err != nil {
			return nil, err
		}
		rev = append(rev, n.name)
		ino = n.parent
	}
	out := make([]string, len(rev))
	for i, s := range rev {
		out[len(rev)-1-i] = s
	}
	return out, nil
}

var _ fsapi.Backend = (*Backend)(nil)
