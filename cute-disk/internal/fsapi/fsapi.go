// Package fsapi is the contract between the filesystem core (internal/vfs) and the
// NFS front end (internal/nfsfs). Everything is inode-based and goroutine-safe.
//
// Errors: implementations return (possibly wrapped) os.ErrNotExist, os.ErrExist,
// os.ErrPermission, os.ErrInvalid, or the syscall errnos ENOTEMPTY, ENOTDIR, EISDIR,
// ENOSPC, EIO, so callers can test with errors.Is.
package fsapi

import (
	"os"
	"time"
)

// Ino is a stable inode number. It is never 0 and never reused while the index lives.
type Ino uint64

// RootIno is the inode of the root directory.
const RootIno Ino = 1

// Attr describes one inode.
type Attr struct {
	Ino    Ino
	Mode   os.FileMode // includes os.ModeDir / os.ModeSymlink type bits + permission bits
	Size   int64       // bytes; 0 for directories
	Nlink  uint32
	Mtime  time.Time
	Ctime  time.Time
	Atime  time.Time
	Target string // symlink target, "" otherwise
}

func (a Attr) IsDir() bool { return a.Mode.IsDir() }

// DirEntry is one name in a directory listing (never includes "." or "..").
type DirEntry struct {
	Name string
	Attr Attr
}

// SetAttr carries optional attribute changes; nil fields are left alone.
type SetAttr struct {
	Mode  *os.FileMode // permission bits only
	Size  *int64       // truncate / extend
	Mtime *time.Time
	Atime *time.Time
}

// FSStat reports capacity for `df` / Finder.
type FSStat struct {
	TotalBytes, FreeBytes uint64
	TotalFiles, FreeFiles uint64
}

// Backend is what the NFS layer needs from the filesystem core.
type Backend interface {
	GetAttr(ino Ino) (Attr, error)
	Lookup(parent Ino, name string) (Attr, error)
	ReadDir(dir Ino) ([]DirEntry, error)

	Create(parent Ino, name string, mode os.FileMode) (Attr, error) // fails with os.ErrExist if present
	Mkdir(parent Ino, name string, mode os.FileMode) (Attr, error)
	Symlink(parent Ino, name, target string) (Attr, error)
	Remove(parent Ino, name string) error                                      // files, symlinks, and EMPTY dirs (else ENOTEMPTY)
	Rename(oldParent Ino, oldName string, newParent Ino, newName string) error // replaces target like rename(2)

	ReadAt(ino Ino, p []byte, off int64) (int, error) // io.EOF semantics like os.File.ReadAt
	WriteAt(ino Ino, p []byte, off int64) (int, error)
	SetAttr(ino Ino, s SetAttr) (Attr, error)
	Fsync(ino Ino) error // data durable locally (NOT necessarily uploaded)

	StatFS() (FSStat, error)

	// Path returns the components from the root to ino (empty for the root), so NFS
	// file handles can be the inode number and survive daemon restarts.
	// Hard links are not supported, so every inode has exactly one path.
	Path(ino Ino) ([]string, error)
}
