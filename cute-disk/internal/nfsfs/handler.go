package nfsfs

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io/fs"
	"math"
	"net"
	"sync"
	"time"

	"github.com/go-git/go-billy/v5"
	nfs "github.com/willscott/go-nfs"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// HandleSize is the length of our NFS file handles: 8-byte disk ID + 8-byte inode,
// both big-endian.
const HandleSize = 16

// ErrStaleHandle is returned by FromHandle for handles that are malformed, from a
// different disk, or name an inode that no longer exists (go-nfs answers
// NFS3ERR_STALE for any FromHandle error).
var ErrStaleHandle = errors.New("nfsfs: stale file handle")

// handler is the go-nfs Handler. File handles are derived from inode numbers, so
// unlike go-nfs's CachingHandler they need no server-side state and stay valid
// across daemon restarts.
type handler struct {
	fs     *FS
	diskID uint64
	uid    uint32

	lmu      sync.Mutex
	listings map[uint64]listing // cookie verifier -> snapshot
}

type listing struct {
	path    string
	gen     uint64
	at      time.Time
	entries []fs.FileInfo
}

func newHandler(f *FS, diskID uint64) *handler {
	return &handler{fs: f, diskID: diskID, uid: f.uid, listings: map[uint64]listing{}}
}

var (
	_ nfs.Handler        = (*handler)(nil)
	_ nfs.CachingHandler = (*handler)(nil)
)

// MakeHandle builds the file handle for ino on disk diskID.
func MakeHandle(diskID uint64, ino fsapi.Ino) []byte {
	h := make([]byte, HandleSize)
	binary.BigEndian.PutUint64(h[:8], diskID)
	binary.BigEndian.PutUint64(h[8:], uint64(ino))
	return h
}

// ParseHandle is the inverse of MakeHandle; it fails for handles of other disks.
func ParseHandle(diskID uint64, fh []byte) (fsapi.Ino, error) {
	if len(fh) != HandleSize || binary.BigEndian.Uint64(fh[:8]) != diskID {
		return 0, ErrStaleHandle
	}
	ino := fsapi.Ino(binary.BigEndian.Uint64(fh[8:]))
	if ino == 0 {
		return 0, ErrStaleHandle
	}
	return ino, nil
}

// Mount answers the MOUNT protocol. Any export path maps to the disk root. Only
// the user running the daemon (or root) may mount: the mount request is made by
// the unprivileged mount_nfs process and carries its AUTH_SYS uid. (AUTH_SYS is
// forgeable, so this only keeps other local users from casually mounting it.)
func (h *handler) Mount(_ context.Context, _ net.Conn, req nfs.MountRequest) (nfs.MountStatus, billy.Filesystem, []nfs.AuthFlavor) {
	if uid, ok := authSysUID(req.Header.Cred.Flavor, req.Header.Cred.Body); ok && uid != h.uid && uid != 0 {
		return nfs.MountStatusErrAcces, nil, nil
	}
	return nfs.MountStatusOk, h.fs, []nfs.AuthFlavor{nfs.AuthFlavorNull}
}

// authSysUID extracts the uid from an AUTH_SYS (flavor 1) credential body:
// stamp, machinename<255>, uid, gid, gids<16>.
func authSysUID(flavor uint32, body []byte) (uint32, bool) {
	if flavor != uint32(nfs.AuthFlavorUnix) || len(body) < 8 {
		return 0, false
	}
	n := int(binary.BigEndian.Uint32(body[4:8]))
	off := 8 + (n+3)&^3
	if n > 255 || len(body) < off+4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(body[off : off+4]), true
}

func (h *handler) Change(billy.Filesystem) billy.Change { return h.fs }

// FSStat reports the backend's capacity (df, Finder's "available").
func (h *handler) FSStat(_ context.Context, _ billy.Filesystem, s *nfs.FSStat) error {
	st, err := h.fs.b.StatFS()
	if err != nil {
		return &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusIO, WrappedErr: err}
	}
	if st.TotalBytes > 0 {
		s.TotalSize = st.TotalBytes
		s.FreeSize = min(st.FreeBytes, st.TotalBytes)
		s.AvailableSize = s.FreeSize
	}
	if st.TotalFiles > 0 {
		s.TotalFiles = st.TotalFiles
		s.FreeFiles = min(st.FreeFiles, st.TotalFiles)
		s.AvailableFiles = s.FreeFiles
	}
	return nil
}

// ToHandle resolves path to its inode. go-nfs calls it only for paths that exist;
// if one vanished meanwhile we return a handle for inode 0, which FromHandle
// rejects as stale.
func (h *handler) ToHandle(_ billy.Filesystem, path []string) []byte {
	a, err := h.fs.walk(path)
	if err != nil {
		return MakeHandle(h.diskID, 0)
	}
	return MakeHandle(h.diskID, a.Ino)
}

func (h *handler) FromHandle(fh []byte) (billy.Filesystem, []string, error) {
	ino, err := ParseHandle(h.diskID, fh)
	if err != nil {
		return nil, nil, err
	}
	p, err := h.fs.b.Path(ino)
	if err != nil {
		return nil, nil, ErrStaleHandle
	}
	return h.fs, p, nil
}

// InvalidateHandle is a no-op: go-nfs calls it after REMOVE (the inode is gone, so
// FromHandle already fails) and after RENAME (the inode moved but is the same
// object, so its handle must keep working).
func (h *handler) InvalidateHandle(billy.Filesystem, []byte) error { return nil }

// HandleLimit: handles are stateless. go-nfs also caps READDIR entries per reply
// at HandleLimit()/2, so this must be large.
func (h *handler) HandleLimit() int { return math.MaxInt32 }

// ---------------------------------------------------------------- READDIR cookies
//
// go-nfs pages directories by index into a sorted listing. To keep paging cheap
// and consistent we remember each listing under its cookie verifier (a hash of
// the path and names, so an unchanged directory always yields the same verifier)
// and reuse it only while nothing on the disk has changed.

const listingTTL = 10 * time.Second

func (h *handler) VerifierFor(path string, contents []fs.FileInfo) uint64 {
	sum := sha256.New()
	sum.Write([]byte(path))
	for _, c := range contents {
		sum.Write([]byte{0})
		sum.Write([]byte(c.Name()))
	}
	v := binary.BigEndian.Uint64(sum.Sum(nil)[:8])
	if v == 0 {
		v = 1
	}
	now := time.Now()
	h.lmu.Lock()
	defer h.lmu.Unlock()
	for k, l := range h.listings {
		if now.Sub(l.at) > listingTTL {
			delete(h.listings, k)
		}
	}
	if len(h.listings) < 256 {
		h.listings[v] = listing{path: path, gen: h.fs.gen.Load(), at: now, entries: contents}
	}
	return v
}

func (h *handler) DataForVerifier(path string, verifier uint64) []fs.FileInfo {
	h.lmu.Lock()
	defer h.lmu.Unlock()
	l, ok := h.listings[verifier]
	if !ok || l.path != path || l.gen != h.fs.gen.Load() || time.Since(l.at) > listingTTL {
		return nil
	}
	return l.entries
}
