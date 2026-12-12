// Package vfs is Cute Disk's filesystem core: an inode-based read-write filesystem
// (implementing fsapi.Backend) whose file contents live as encrypted, deduplicated
// chunks packed into blobs on a remote.Remote, with a local SQLite index, a local
// plaintext staging area for dirty data and an LRU read cache.
//
// Storage model
//
//   - Files are split into fixed blocks (4 MiB). Block i covers [i*bs, (i+1)*bs).
//     A block's content may be shorter than bs; bytes past it (up to the file size)
//     read as zeros, as do missing (sparse) blocks.
//   - A clean block points at a chunk: the block's plaintext, sealed with
//     AES-GCM (ad = chunk ID), ID = keys.ChunkID(plaintext). Chunks are refcounted
//     (one ref per block pointing at them) and deduplicated by ID.
//   - Chunks are packed into packs (pack.Builder) and uploaded with Remote.Put;
//     the index records (pack, off, len) per chunk; reads fetch only that range.
//
// # Dirty data
//
// A dirty block's bytes live in DataDir/staging/<ino>-<idx> (plaintext). The
// staging directory is the single source of truth for dirtiness: there is no
// "dirty" column in the index, so the two can never disagree after a crash. On
// Open every staging file becomes a dirty block again.
//
// The first write to a clean block never fetches the old chunk: the block enters
// "overlay" mode. Its staging file is sparse and a sidecar <ino>-<idx>.ext
// (append-only (off,end) u32 pairs) records which byte ranges the staging file is
// authoritative for; everything else still comes from the old ("base") chunk. The
// uploader merges the base into the staging file (fetching it if needed) before
// chunking, so writes stay local-fast even for in-place edits of remote-only
// files. The base chunk's reference is held until the new chunk is committed.
//
// # Index
//
// SQLite (modernc, WAL) in DataDir/index.sqlite; everything is also held in memory
// and namespace changes are written through synchronously. Size/mtime changes from
// WriteAt are flushed lazily (≤1 s, and on Fsync/upload/snapshot/Close); after a
// crash, sizes are recovered as max(index size, end of every staging file).
//
// # Snapshots and restore
//
// See snapshot.go. The pinned remote blob is a fixed-size (256 byte) plaintext
// "pointer" holding the snapshot blob's ref and size, because Remote.Get needs a
// length. Packs that become unreferenced are only deleted remotely after a newer
// snapshot (which no longer references them) has been pinned, so the pinned
// snapshot is always restorable.
package vfs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
	"github.com/Vaib215/cute-apps/cute-disk/internal/pack"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

// Defaults for zero Config fields.
const (
	DefaultBlockSize     = 4 << 20
	DefaultFlushIdle     = 5 * time.Second
	DefaultPackIdle      = 10 * time.Second
	DefaultSnapshotEvery = 5 * time.Minute
	DefaultCacheMax      = 4 << 30

	// readAhead is how many blocks past a sequential read are prefetched.
	readAhead = 4
	// virtualCapacity is what StatFS reports as the disk size.
	virtualCapacity = 1 << 50 // 1 PiB
	virtualInodes   = 1 << 40
)

// Config configures Open.
type Config struct {
	DataDir, CacheDir string
	CacheMax          int64 // read cache bound in bytes; 0 → DefaultCacheMax
	Keys              *crypt.Keys
	WrappedMaster     []byte // password-wrapped master key, embedded in every snapshot
	Remote            remote.Remote

	FlushIdle, PackIdle, SnapshotEvery time.Duration // zero → defaults
	Logger                             *slog.Logger

	// Backpressure (room.go): writes wait while not-yet-uploaded data ≥ MaxDirty or
	// free space on the staging volume < MinFree. Zero disables each limit.
	MaxDirty, MinFree int64
	// CanUpload reports whether uploads can currently make progress (not paused,
	// online). If false while over a limit, writes fail with ENOSPC instead of waiting.
	CanUpload func() bool

	// Test knobs (unexported so the public API stays fixed).
	blockSize  int64         // 0 → DefaultBlockSize; fixed when the index is created
	packTarget int64         // 0 → pack.TargetSize
	retryBase  time.Duration // first upload retry backoff; 0 → 500ms
}

// Status is a point-in-time summary for the menu-bar UI.
type Status struct {
	DirtyBytes     int64 // bytes in dirty (not yet uploaded) blocks
	DirtyBlocks    int
	UploadingBytes int64 // bytes in the pack being built / uploaded
	Packs          int   // live packs in the index
	CacheBytes     int64 // read cache usage
	Throttled      bool  // a writer is waiting for uploads to free staging space
	LastUpload     time.Time
	LastSnapshot   time.Time
	LastError      string // last upload/snapshot error; cleared by the next success
}

// ErrClosed is returned by every operation after Close.
var ErrClosed = fmt.Errorf("vfs: closed: %w", os.ErrClosed)

// errno is a syscall errno that, unlike syscall.Errno, does not claim to be
// os.ErrExist (ENOTEMPTY does), so callers mapping errors with errors.Is in any
// order get the right code. EINVAL also matches os.ErrInvalid.
type errno syscall.Errno

func (e errno) Error() string { return syscall.Errno(e).Error() }
func (e errno) Is(t error) bool {
	if t == syscall.Errno(e) {
		return true
	}
	return syscall.Errno(e) == syscall.EINVAL && t == os.ErrInvalid
}
func (e errno) As(t any) bool {
	if p, ok := t.(*syscall.Errno); ok {
		*p = syscall.Errno(e)
		return true
	}
	return false
}

var (
	errNotEmpty = errno(syscall.ENOTEMPTY)
	errNotDir   = errno(syscall.ENOTDIR)
	errIsDir    = errno(syscall.EISDIR)
	errInval    = errno(syscall.EINVAL)
)

func eio(err error) error { return fmt.Errorf("vfs: %w: %v", syscall.EIO, err) }

// inode is one file, directory or symlink. All fields are guarded by FS.mu except
// dataMu, which serialises access to the inode's staging files (writers and
// truncation exclusive, readers and the uploader shared).
type inode struct {
	ino    fsapi.Ino
	parent fsapi.Ino
	name   string
	mode   os.FileMode
	size   int64
	mtime  int64 // ns
	ctime  int64
	atime  int64
	target string

	children map[string]*inode // directories
	nsubdirs int
	sorted   []string // cached sorted child names; nil = stale

	blocks map[int64]*block // regular files; only blocks that exist

	deleted   bool
	metaDirty bool  // size/mtime not yet written to the index
	readEnd   int64 // end of the previous read, for read-ahead detection

	dataMu sync.RWMutex
}

func (in *inode) isDir() bool { return in.mode.IsDir() }

// block is one bs-sized slice of a file. Guarded by FS.mu.
type block struct {
	in  *inode
	idx int64

	// The committed chunk: the clean content, or the overlay base while dirty.
	chunk    crypt.ID
	hasChunk bool
	clen     int64 // plaintext length of chunk

	dirty   bool    // staging file is authoritative (see overlay)
	overlay bool    // dirty and staging is authoritative only within ext
	ext     extents // overlay coverage
	dlen    int64   // logical content length while dirty
	stale   bool    // clean, but staging still holds exactly chunk's bytes (pending move to cache)
	gen     uint64  // bumped on every modification
	queued  bool    // sitting in the uploader's pack builder

	lastWrite time.Time
}

type chunkInfo struct {
	pack     int64
	off, len int64 // sealed range within the pack blob
	refs     int64
}

func (c *chunkInfo) plainLen() int64 { return c.len - crypt.Overhead }

type packInfo struct {
	id      int64
	ref     remote.Ref
	size    int64
	live    int64
	created int64
}

type pendingDelete struct {
	ref   remote.Ref
	epoch int64
}

// FS is the filesystem. It implements fsapi.Backend.
type FS struct {
	cfg        Config
	log        *slog.Logger
	keys       *crypt.Keys
	rem        remote.Remote
	bs         int64
	packTarget int64
	retryBase  time.Duration
	flushIdle  time.Duration
	packIdle   time.Duration
	snapEvery  time.Duration

	dataDir, stagingDir string
	cache               *readCache

	db  *sql.DB // single connection; all writes happen under mu
	rdb *sql.DB // separate connection for VACUUM INTO
	st  stmts

	mu         sync.Mutex
	closed     bool
	inodes     map[fsapi.Ino]*inode
	nextIno    fsapi.Ino
	chunks     map[crypt.ID]*chunkInfo
	packs      map[int64]*packInfo
	nextPack   int64
	dirty      map[*block]struct{}
	metaDirty  map[*inode]struct{}
	usedBytes  int64 // sum of file sizes
	changeSeq  uint64
	snapSeq    uint64 // changeSeq captured by the last snapshot
	snapEpoch  int64
	snapRef    remote.Ref
	snapPtr    remote.Ref
	pendingDel []pendingDelete
	lastErr    string
	lastUpload time.Time
	lastSnap   time.Time

	uploading atomic.Int64

	sf          singleflight.Group
	prefetchSem chan struct{}
	throttled   throttledFlag

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	reqs   chan request

	up uploaderState // owned by the uploader goroutine
}

var _ fsapi.Backend = (*FS)(nil)

// Open opens (or creates) the filesystem in cfg.DataDir and starts its workers.
func Open(cfg Config) (*FS, error) {
	if cfg.DataDir == "" || cfg.CacheDir == "" || cfg.Keys == nil || cfg.Remote == nil {
		return nil, errors.New("vfs: DataDir, CacheDir, Keys and Remote are required")
	}
	f := &FS{
		cfg:        cfg,
		log:        cfg.Logger,
		keys:       cfg.Keys,
		rem:        cfg.Remote,
		packTarget: cfg.packTarget,
		retryBase:  cfg.retryBase,
		flushIdle:  cfg.FlushIdle,
		packIdle:   cfg.PackIdle,
		snapEvery:  cfg.SnapshotEvery,
		dataDir:    cfg.DataDir,
		stagingDir: filepath.Join(cfg.DataDir, "staging"),
		inodes:     map[fsapi.Ino]*inode{},
		chunks:     map[crypt.ID]*chunkInfo{},
		packs:      map[int64]*packInfo{},
		dirty:      map[*block]struct{}{},
		metaDirty:  map[*inode]struct{}{},
		reqs:       make(chan request),
		nextPack:   1,
		nextIno:    2,
	}
	if f.log == nil {
		f.log = slog.New(slog.DiscardHandler)
	}
	if f.packTarget <= 0 {
		f.packTarget = pack.TargetSize
	}
	if f.retryBase <= 0 {
		f.retryBase = 500 * time.Millisecond
	}
	if f.flushIdle <= 0 {
		f.flushIdle = DefaultFlushIdle
	}
	if f.packIdle <= 0 {
		f.packIdle = DefaultPackIdle
	}
	if f.snapEvery <= 0 {
		f.snapEvery = DefaultSnapshotEvery
	}
	cacheMax := cfg.CacheMax
	if cacheMax <= 0 {
		cacheMax = DefaultCacheMax
	}
	for _, d := range []string{cfg.DataDir, f.stagingDir, cfg.CacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("vfs: %w", err)
		}
	}
	var err error
	if f.cache, err = openCache(cfg.CacheDir, cacheMax); err != nil {
		return nil, err
	}
	if err := f.openDB(cfg.blockSize); err != nil {
		return nil, err
	}
	if err := f.load(); err != nil {
		f.db.Close()
		f.rdb.Close()
		return nil, err
	}
	if err := f.recoverStaging(); err != nil {
		f.db.Close()
		f.rdb.Close()
		return nil, err
	}
	f.prefetchSem = make(chan struct{}, 4)
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.up.reset(f.keys)
	f.wg.Add(2)
	go f.runUploader()
	go f.runMetaFlusher()
	return f, nil
}

// Close stops the workers and closes the index. Dirty data stays in staging and is
// picked up by the next Open. A pack upload in flight is abandoned (its blocks
// stay dirty).
func (f *FS) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.mu.Unlock()
	f.cancel()
	f.wg.Wait()
	f.mu.Lock()
	err := f.flushMetaLocked()
	f.mu.Unlock()
	if e := f.rdb.Close(); err == nil {
		err = e
	}
	if e := f.db.Close(); err == nil {
		err = e
	}
	return err
}

// Status reports upload/cache state.
func (f *FS) Status() Status {
	f.mu.Lock()
	s := Status{
		DirtyBlocks:  len(f.dirty),
		Packs:        len(f.packs),
		LastUpload:   f.lastUpload,
		LastSnapshot: f.lastSnap,
		LastError:    f.lastErr,
	}
	for b := range f.dirty {
		s.DirtyBytes += b.dlen
	}
	f.mu.Unlock()
	s.UploadingBytes = f.uploading.Load()
	s.CacheBytes = f.cache.bytes()
	s.Throttled = f.throttled.n.Load() > 0
	return s
}

func (f *FS) setErr(err error) {
	f.mu.Lock()
	f.lastErr = err.Error()
	f.mu.Unlock()
}

func (f *FS) stagingPath(ino fsapi.Ino, idx int64) string {
	return filepath.Join(f.stagingDir, fmt.Sprintf("%d-%d", ino, idx))
}

func (f *FS) sidecarPath(ino fsapi.Ino, idx int64) string {
	return f.stagingPath(ino, idx) + ".ext"
}
