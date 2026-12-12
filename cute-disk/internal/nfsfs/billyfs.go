// Package nfsfs exposes an fsapi.Backend over a local NFSv3 server (go-nfs) and
// mounts it on macOS without root.
//
// Layers:
//   - FS (this file) is a billy.Filesystem + billy.Change over the inode-based
//     backend. go-nfs is path-based, so every path is resolved with Lookup from the
//     root; open files are thin handles doing ReadAt/WriteAt on the backend.
//   - handler (handler.go) is the go-nfs Handler: file handles are
//     diskID||inode, so they survive daemon restarts.
//   - Serve / Mount / Unmount (server.go, mount_darwin.go).
package nfsfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs/file"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// FS adapts an fsapi.Backend to billy.Filesystem + billy.Change for go-nfs.
// It is safe for concurrent use.
type FS struct {
	b        fsapi.Backend
	uid, gid uint32

	// gen counts namespace and data mutations; cached directory listings are only
	// reused while it is unchanged.
	gen atomic.Uint64

	dirtyMu sync.Mutex
	dirty   map[fsapi.Ino]struct{}
}

// NewFS wraps b. Every object is reported as owned by the current user so Finder
// and the kernel treat files as the user's own.
func NewFS(b fsapi.Backend) *FS {
	return &FS{
		b:     b,
		uid:   uint32(os.Getuid()),
		gid:   uint32(os.Getgid()),
		dirty: map[fsapi.Ino]struct{}{},
	}
}

var (
	_ billy.Filesystem = (*FS)(nil)
	_ billy.Change     = (*FS)(nil)
	_ billy.Capable    = (*FS)(nil)
)

// ---------------------------------------------------------------- paths

// split turns a billy path into components. "" and "/" are the root.
func split(p string) ([]string, error) {
	var out []string
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			return nil, syscall.EINVAL
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *FS) walk(parts []string) (fsapi.Attr, error) {
	a, err := f.b.GetAttr(fsapi.RootIno)
	if err != nil {
		return a, err
	}
	for _, name := range parts {
		if !a.IsDir() {
			return fsapi.Attr{}, syscall.ENOTDIR
		}
		if a, err = f.b.Lookup(a.Ino, name); err != nil {
			return fsapi.Attr{}, err
		}
	}
	return a, nil
}

// resolve returns the attributes of the object at p (never following symlinks).
func (f *FS) resolve(p string) (fsapi.Attr, error) {
	parts, err := split(p)
	if err != nil {
		return fsapi.Attr{}, err
	}
	return f.walk(parts)
}

// resolveParent returns the parent directory inode and final name of p.
func (f *FS) resolveParent(p string) (fsapi.Ino, string, error) {
	parts, err := split(p)
	if err != nil {
		return 0, "", err
	}
	if len(parts) == 0 {
		return 0, "", syscall.EINVAL // the root has no parent entry
	}
	d, err := f.walk(parts[:len(parts)-1])
	if err != nil {
		return 0, "", err
	}
	if !d.IsDir() {
		return 0, "", syscall.ENOTDIR
	}
	return d.Ino, parts[len(parts)-1], nil
}

func (f *FS) mutated() { f.gen.Add(1) }

func (f *FS) markDirty(ino fsapi.Ino) {
	f.dirtyMu.Lock()
	f.dirty[ino] = struct{}{}
	f.dirtyMu.Unlock()
}

// Flush fsyncs every inode written since the last Flush. NFS WRITE replies always
// claim FILE_SYNC (go-nfs hard-codes it), so the server calls this on a short
// timer instead of per write.
func (f *FS) Flush() error {
	f.dirtyMu.Lock()
	inos := f.dirty
	f.dirty = map[fsapi.Ino]struct{}{}
	f.dirtyMu.Unlock()
	var first error
	for ino := range inos {
		if err := f.b.Fsync(ino); err != nil && !errors.Is(err, os.ErrNotExist) && first == nil {
			first = err
		}
	}
	return first
}

// ---------------------------------------------------------------- file info

type fileInfo struct {
	name     string
	a        fsapi.Attr
	uid, gid uint32
}

func (f *FS) info(name string, a fsapi.Attr) *fileInfo {
	return &fileInfo{name: name, a: a, uid: f.uid, gid: f.gid}
}

func (i *fileInfo) Name() string       { return i.name }
func (i *fileInfo) Mode() os.FileMode  { return i.a.Mode }
func (i *fileInfo) ModTime() time.Time { return i.a.Mtime }
func (i *fileInfo) IsDir() bool        { return i.a.IsDir() }
func (i *fileInfo) Size() int64 {
	if i.a.Mode&os.ModeSymlink != 0 && i.a.Size == 0 {
		return int64(len(i.a.Target))
	}
	return i.a.Size
}

// Sys feeds go-nfs the NFS fileid (the inode; 0 would make macOS hide entries),
// link count and owner.
func (i *fileInfo) Sys() any {
	nlink := i.a.Nlink
	if nlink == 0 {
		nlink = 1
	}
	return &file.FileInfo{Nlink: nlink, UID: i.uid, GID: i.gid, Fileid: uint64(i.a.Ino)}
}

// ---------------------------------------------------------------- billy.Basic

func (f *FS) Capabilities() billy.Capability { return billy.DefaultCapabilities }

func (f *FS) Join(elem ...string) string {
	var parts []string
	for _, e := range elem {
		if e = strings.Trim(e, "/"); e != "" {
			parts = append(parts, e)
		}
	}
	return strings.Join(parts, "/")
}

func (f *FS) Create(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (f *FS) Open(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDONLY, 0)
}

// OpenFile opens or creates a file. O_EXCL is honoured only together with
// O_CREATE (as in POSIX): go-nfs's SETATTR-size path opens existing files with
// O_WRONLY|O_EXCL, and billy's memfs rejecting that is what made every
// ftruncate() — and so every fcopyfile()/cp — fail with EIO.
func (f *FS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	parts, err := split(name)
	if err != nil {
		return nil, pathErr("open", name, err)
	}
	var a fsapi.Attr
	if len(parts) == 0 {
		a, err = f.b.GetAttr(fsapi.RootIno)
	} else {
		var parent fsapi.Ino
		parent, _, err = f.resolveParent(name)
		if err != nil {
			return nil, pathErr("open", name, err)
		}
		last := parts[len(parts)-1]
		a, err = f.b.Lookup(parent, last)
		if errors.Is(err, os.ErrNotExist) && flag&os.O_CREATE != 0 {
			a, err = f.b.Create(parent, last, perm.Perm())
			if err == nil {
				f.mutated()
			} else if errors.Is(err, os.ErrExist) && flag&os.O_EXCL == 0 {
				a, err = f.b.Lookup(parent, last) // lost a create race; open it
			}
		} else if err == nil && flag&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL {
			err = os.ErrExist
		}
	}
	if err != nil {
		return nil, pathErr("open", name, err)
	}
	writable := flag&(os.O_WRONLY|os.O_RDWR) != 0
	if a.IsDir() && writable {
		return nil, pathErr("open", name, syscall.EISDIR)
	}
	if flag&os.O_TRUNC != 0 && writable && a.Size > 0 && a.Mode.IsRegular() {
		zero := int64(0)
		if a, err = f.b.SetAttr(a.Ino, fsapi.SetAttr{Size: &zero}); err != nil {
			return nil, pathErr("truncate", name, err)
		}
		f.mutated()
	}
	return &billyFile{fs: f, ino: a.Ino, name: strings.Join(parts, "/"), flag: flag}, nil
}

// Stat is Lstat: an NFS server must never follow symlinks (their targets are
// client-side paths), and go-nfs uses Stat in REMOVE/RENAME where following a
// symlink would be wrong.
func (f *FS) Stat(name string) (os.FileInfo, error) { return f.Lstat(name) }

func (f *FS) Lstat(name string) (os.FileInfo, error) {
	a, err := f.resolve(name)
	if err != nil {
		return nil, pathErr("lstat", name, err)
	}
	parts, _ := split(name)
	base := "/"
	if len(parts) > 0 {
		base = parts[len(parts)-1]
	}
	return f.info(base, a), nil
}

func (f *FS) Rename(oldpath, newpath string) error {
	op, on, err := f.resolveParent(oldpath)
	if err != nil {
		return pathErr("rename", oldpath, err)
	}
	np, nn, err := f.resolveParent(newpath)
	if err != nil {
		return pathErr("rename", newpath, err)
	}
	defer f.mutated()
	return pathErr("rename", oldpath, f.b.Rename(op, on, np, nn))
}

func (f *FS) Remove(name string) error {
	p, n, err := f.resolveParent(name)
	if err != nil {
		return pathErr("remove", name, err)
	}
	defer f.mutated()
	return pathErr("remove", name, f.b.Remove(p, n))
}

// ---------------------------------------------------------------- billy.TempFile

func (f *FS) TempFile(dir, prefix string) (billy.File, error) {
	for range 100 {
		var r [6]byte
		_, _ = rand.Read(r[:])
		fh, err := f.OpenFile(f.Join(dir, prefix+hex.EncodeToString(r[:])), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if !os.IsExist(err) {
			return fh, err
		}
	}
	return nil, pathErr("tempfile", dir, os.ErrExist)
}

// ---------------------------------------------------------------- billy.Dir

func (f *FS) ReadDir(name string) ([]os.FileInfo, error) {
	a, err := f.resolve(name)
	if err != nil {
		return nil, pathErr("readdir", name, err)
	}
	if !a.IsDir() {
		return nil, pathErr("readdir", name, syscall.ENOTDIR)
	}
	ents, err := f.b.ReadDir(a.Ino)
	if err != nil {
		return nil, pathErr("readdir", name, err)
	}
	out := make([]os.FileInfo, len(ents))
	for i, e := range ents {
		out[i] = f.info(e.Name, e.Attr)
	}
	return out, nil
}

func (f *FS) MkdirAll(name string, perm os.FileMode) error {
	parts, err := split(name)
	if err != nil {
		return pathErr("mkdir", name, err)
	}
	a, err := f.b.GetAttr(fsapi.RootIno)
	if err != nil {
		return pathErr("mkdir", name, err)
	}
	for _, c := range parts {
		if !a.IsDir() {
			return pathErr("mkdir", name, syscall.ENOTDIR)
		}
		next, err := f.b.Lookup(a.Ino, c)
		if errors.Is(err, os.ErrNotExist) {
			next, err = f.b.Mkdir(a.Ino, c, perm.Perm())
			if errors.Is(err, os.ErrExist) {
				next, err = f.b.Lookup(a.Ino, c)
			} else if err == nil {
				f.mutated()
			}
		}
		if err != nil {
			return pathErr("mkdir", name, err)
		}
		a = next
	}
	if !a.IsDir() {
		return pathErr("mkdir", name, syscall.ENOTDIR)
	}
	return nil
}

// ---------------------------------------------------------------- billy.Symlink

func (f *FS) Symlink(target, link string) error {
	p, n, err := f.resolveParent(link)
	if err != nil {
		return pathErr("symlink", link, err)
	}
	if _, err := f.b.Symlink(p, n, target); err != nil {
		return pathErr("symlink", link, err)
	}
	f.mutated()
	return nil
}

func (f *FS) Readlink(link string) (string, error) {
	a, err := f.resolve(link)
	if err != nil {
		return "", pathErr("readlink", link, err)
	}
	if a.Mode&os.ModeSymlink == 0 {
		return "", pathErr("readlink", link, syscall.EINVAL)
	}
	return a.Target, nil
}

// ---------------------------------------------------------------- billy.Chroot

func (f *FS) Chroot(string) (billy.Filesystem, error) { return nil, billy.ErrNotSupported }
func (f *FS) Root() string                            { return "/" }

// ---------------------------------------------------------------- billy.Change
//
// These are called from go-nfs's SETATTR, which hands our error straight to the
// client, so they return *nfs.NFSStatusError (see statusErr).

func (f *FS) setattr(name string, s fsapi.SetAttr) error {
	a, err := f.resolve(name)
	if err != nil {
		return statusErr(pathErr("setattr", name, err))
	}
	if _, err := f.b.SetAttr(a.Ino, s); err != nil {
		return statusErr(pathErr("setattr", name, err))
	}
	f.mutated()
	return nil
}

func (f *FS) Chmod(name string, mode os.FileMode) error {
	m := mode.Perm()
	return f.setattr(name, fsapi.SetAttr{Mode: &m})
}

// Chown / Lchown are accepted and ignored: every object belongs to the mounting
// user, and refusing would break `cp -p`, Finder copies and ditto.
func (f *FS) Lchown(string, int, int) error { return nil }
func (f *FS) Chown(string, int, int) error  { return nil }

func (f *FS) Chtimes(name string, atime, mtime time.Time) error {
	return f.setattr(name, fsapi.SetAttr{Atime: &atime, Mtime: &mtime})
}

// ---------------------------------------------------------------- billy.File

// billyFile is an open file: just an inode plus a cursor. Nothing is buffered.
type billyFile struct {
	fs   *FS
	ino  fsapi.Ino
	name string
	flag int

	mu    sync.Mutex
	off   int64
	wrote bool
}

func (h *billyFile) Name() string { return h.name }

func (h *billyFile) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		m, err := h.fs.b.ReadAt(h.ino, p[n:], off+int64(n))
		n += m
		if err != nil {
			if err == io.EOF {
				return n, io.EOF
			}
			return n, pathErr("read", h.name, err)
		}
		if m == 0 {
			return n, io.ErrNoProgress
		}
	}
	return n, nil
}

func (h *billyFile) Read(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, err := h.ReadAt(p, h.off)
	h.off += int64(n)
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}

func (h *billyFile) WriteAt(p []byte, off int64) (int, error) {
	if h.flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return 0, pathErr("write", h.name, syscall.EBADF)
	}
	n, err := h.fs.b.WriteAt(h.ino, p, off)
	if n > 0 {
		h.wrote = true
		h.fs.mutated()
	}
	if err != nil {
		return n, pathErr("write", h.name, err)
	}
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (h *billyFile) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.flag&os.O_APPEND != 0 {
		a, err := h.fs.b.GetAttr(h.ino)
		if err != nil {
			return 0, pathErr("write", h.name, err)
		}
		h.off = a.Size
	}
	n, err := h.WriteAt(p, h.off)
	h.off += int64(n)
	return n, err
}

func (h *billyFile) Seek(offset int64, whence int) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = h.off
	case io.SeekEnd:
		a, err := h.fs.b.GetAttr(h.ino)
		if err != nil {
			return 0, pathErr("seek", h.name, err)
		}
		base = a.Size
	default:
		return 0, pathErr("seek", h.name, syscall.EINVAL)
	}
	if base+offset < 0 {
		return 0, pathErr("seek", h.name, syscall.EINVAL)
	}
	h.off = base + offset
	return h.off, nil
}

// Truncate is reached from SETATTR (size), so it returns *nfs.NFSStatusError.
func (h *billyFile) Truncate(size int64) error {
	if _, err := h.fs.b.SetAttr(h.ino, fsapi.SetAttr{Size: &size}); err != nil {
		return statusErr(pathErr("truncate", h.name, err))
	}
	h.wrote = true
	h.fs.mutated()
	return nil
}

func (h *billyFile) Close() error {
	if h.wrote {
		h.fs.markDirty(h.ino)
	}
	return nil
}

func (h *billyFile) Lock() error   { return nil }
func (h *billyFile) Unlock() error { return nil }
