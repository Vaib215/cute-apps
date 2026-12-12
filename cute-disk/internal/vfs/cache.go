package vfs

import (
	"container/list"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
)

// readCache is an LRU of plaintext chunks, one file per chunk named by its hex ID.
// Recency is tracked in memory and rebuilt from file access times on start.
type readCache struct {
	dir string
	max int64

	mu    sync.Mutex
	m     map[crypt.ID]*list.Element // *centry
	lru   *list.List                 // front = most recently used
	total int64
}

type centry struct {
	id   crypt.ID
	size int64
}

func openCache(dir string, max int64) (*readCache, error) {
	c := &readCache{dir: dir, max: max, m: map[crypt.ID]*list.Element{}, lru: list.New()}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("vfs: read cache dir: %w", err)
	}
	type found struct {
		id    crypt.ID
		size  int64
		atime time.Time
	}
	var fs []found
	for _, e := range ents {
		var id crypt.ID
		b, err := hex.DecodeString(e.Name())
		if err != nil || len(b) != len(id) || !e.Type().IsRegular() {
			os.Remove(filepath.Join(dir, e.Name())) // temp files from a crash
			continue
		}
		copy(id[:], b)
		info, err := e.Info()
		if err != nil {
			continue
		}
		at := info.ModTime()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			at = time.Unix(st.Atimespec.Unix())
		}
		fs = append(fs, found{id, info.Size(), at})
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].atime.Before(fs[j].atime) })
	for _, x := range fs {
		c.m[x.id] = c.lru.PushFront(&centry{x.id, x.size})
		c.total += x.size
	}
	c.mu.Lock()
	c.evictLocked()
	c.mu.Unlock()
	return c, nil
}

func (c *readCache) path(id crypt.ID) string { return filepath.Join(c.dir, id.String()) }

func (c *readCache) bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

func (c *readCache) has(id crypt.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id] != nil
}

// readAt reads dst from chunk id at off. It returns false on a miss (absent,
// evicted or wrong size; wrong-size entries are dropped).
func (c *readCache) readAt(id crypt.ID, size int64, dst []byte, off int64) bool {
	c.mu.Lock()
	el := c.m[id]
	if el == nil {
		c.mu.Unlock()
		return false
	}
	if el.Value.(*centry).size != size {
		c.removeLocked(el)
		c.mu.Unlock()
		return false
	}
	c.lru.MoveToFront(el)
	c.mu.Unlock()
	fh, err := os.Open(c.path(id))
	if err != nil {
		c.remove(id)
		return false
	}
	defer fh.Close()
	n, err := fh.ReadAt(dst, off)
	if n < len(dst) {
		if err == nil || err == io.EOF {
			c.remove(id) // truncated file
		}
		return false
	}
	return true
}

// readAll returns the whole chunk, or nil on a miss.
func (c *readCache) readAll(id crypt.ID, size int64) []byte {
	b := make([]byte, size)
	if size == 0 {
		if c.has(id) {
			return b
		}
		return nil
	}
	if !c.readAt(id, size, b, 0) {
		return nil
	}
	return b
}

// put stores plain as chunk id.
func (c *readCache) put(id crypt.ID, plain []byte) error {
	if c.has(id) {
		return nil
	}
	tmp, err := os.CreateTemp(c.dir, "tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(plain)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.path(id))
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	c.add(id, int64(len(plain)))
	return nil
}

// adopt moves an uploaded staging file (whose content is chunk id) into the cache.
func (c *readCache) adopt(id crypt.ID, path string, size int64) error {
	if c.has(id) {
		return os.Remove(path)
	}
	err := os.Rename(path, c.path(id))
	if errors.Is(err, syscall.EXDEV) {
		var b []byte
		if b, err = os.ReadFile(path); err == nil {
			if err = c.put(id, b); err == nil {
				return os.Remove(path)
			}
		}
	}
	if err != nil {
		return err
	}
	c.add(id, size)
	return nil
}

func (c *readCache) add(id crypt.ID, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.m[id]; el != nil {
		e := el.Value.(*centry)
		c.total += size - e.size
		e.size = size
		c.lru.MoveToFront(el)
	} else {
		c.m[id] = c.lru.PushFront(&centry{id, size})
		c.total += size
	}
	c.evictLocked()
}

func (c *readCache) evictLocked() {
	for c.total > c.max && c.lru.Len() > 1 {
		c.removeLocked(c.lru.Back())
	}
}

func (c *readCache) removeLocked(el *list.Element) {
	e := el.Value.(*centry)
	c.lru.Remove(el)
	delete(c.m, e.id)
	c.total -= e.size
	os.Remove(c.path(e.id))
}

func (c *readCache) remove(id crypt.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.m[id]; el != nil {
		c.removeLocked(el)
	}
}

// dropAll empties the cache (tests).
func (c *readCache) dropAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.lru.Len() > 0 {
		c.removeLocked(c.lru.Back())
	}
}

// --- fetching -------------------------------------------------------------------

var errChunkGone = errors.New("vfs: chunk no longer in index")

// fetchChunk downloads, decrypts and verifies a chunk, stores it in the cache and
// returns its plaintext. Concurrent calls for the same chunk share one download.
func (f *FS) fetchChunk(id crypt.ID) ([]byte, error) {
	v, err, _ := f.sf.Do(string(id[:]), func() (any, error) {
		f.mu.Lock()
		c := f.chunks[id]
		var p *packInfo
		if c != nil {
			p = f.packs[c.pack]
		}
		var off, n int64
		if c != nil {
			off, n = c.off, c.len
		}
		f.mu.Unlock()
		if c == nil || p == nil {
			return nil, errChunkGone
		}
		if b := f.cache.readAll(id, n-crypt.Overhead); b != nil {
			return b, nil
		}
		sealed, err := f.rem.Get(f.ctx, p.ref, off, n)
		if err != nil {
			return nil, fmt.Errorf("fetch chunk %s from pack %s: %w", id, p.ref, err)
		}
		plain, err := f.keys.Open(sealed, id[:])
		if err != nil {
			return nil, fmt.Errorf("chunk %s: %w", id, err)
		}
		if f.keys.ChunkID(plain) != id {
			return nil, fmt.Errorf("chunk %s: content does not match its ID", id)
		}
		if err := f.cache.put(id, plain); err != nil {
			f.log.Warn("vfs: cache write failed", "err", err)
		}
		return plain, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

// chunkPlain returns a chunk's plaintext from the cache or the remote.
func (f *FS) chunkPlain(id crypt.ID, clen int64) ([]byte, error) {
	if b := f.cache.readAll(id, clen); b != nil {
		return b, nil
	}
	return f.fetchChunk(id)
}

// prefetchLocked starts a background download of id if a slot is free. Caller
// holds mu (which orders it against Close).
func (f *FS) prefetchLocked(id crypt.ID) {
	if f.closed || f.ctx == nil {
		return
	}
	select {
	case f.prefetchSem <- struct{}{}:
	default:
		return
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		defer func() { <-f.prefetchSem }()
		if !f.cache.has(id) {
			if _, err := f.fetchChunk(id); err != nil && !errors.Is(err, errChunkGone) && f.ctx.Err() == nil {
				f.log.Warn("vfs: prefetch failed", "chunk", id, "err", err)
			}
		}
	}()
}
