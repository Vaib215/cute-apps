package vfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// maxFileSize keeps block offsets well inside int64 and sidecar offsets in u32.
const maxFileSize = 1 << 50

var errFBig = errno(syscall.EFBIG)

func (f *FS) fileInode(ino fsapi.Ino) (*inode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, err := f.getLocked(ino)
	if err != nil {
		return nil, err
	}
	if in.isDir() {
		return nil, errIsDir
	}
	if !in.mode.IsRegular() {
		return nil, errInval
	}
	return in, nil
}

// blockLive reports whether b is still the block at its index. Caller holds mu.
func blockLive(b *block) bool {
	return !b.in.deleted && b.in.blocks[b.idx] == b
}

// --- write path -----------------------------------------------------------------

func (f *FS) WriteAt(ino fsapi.Ino, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errInval
	}
	in, err := f.fileInode(ino)
	if err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off+int64(len(p)) > maxFileSize || off+int64(len(p)) < off {
		return 0, errFBig
	}
	if err := f.waitForRoom(); err != nil {
		return 0, err
	}
	in.dataMu.Lock()
	defer in.dataMu.Unlock()
	done := 0
	for done < len(p) {
		pos := off + int64(done)
		idx := pos / f.bs
		boff := pos - idx*f.bs
		n := int(min(int64(len(p)-done), f.bs-boff))
		if err := f.writeBlock(in, idx, boff, p[done:done+n]); err != nil {
			f.finishWrite(in, off+int64(done))
			return done, err
		}
		done += n
	}
	f.finishWrite(in, off+int64(done))
	return done, nil
}

// finishWrite updates size and mtime after a write ending at end.
func (f *FS) finishWrite(in *inode, end int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.deleted {
		return
	}
	if end > in.size {
		f.usedBytes += end - in.size
		in.size = end
	}
	now := time.Now().UnixNano()
	in.mtime, in.ctime = now, now
	if !in.metaDirty {
		in.metaDirty = true
		f.metaDirty[in] = struct{}{}
	}
}

const (
	createNone = iota
	createFresh
	createOverlay
)

// writeBlock writes data at boff within block idx. Caller holds in.dataMu.
func (f *FS) writeBlock(in *inode, idx, boff int64, data []byte) error {
	f.mu.Lock()
	if in.deleted {
		f.mu.Unlock()
		return os.ErrNotExist
	}
	b := in.blocks[idx]
	if b == nil {
		b = &block{in: in, idx: idx}
		in.blocks[idx] = b
	}
	create := createNone
	prevDlen := b.dlen
	switch {
	case b.dirty:
		// Invalidate any upload of the current content before touching the file.
		b.gen++
	case b.stale: // staging already holds exactly the chunk's bytes
		prevDlen = b.clen
	case b.hasChunk:
		create = createOverlay
		prevDlen = b.clen
	default:
		create = createFresh
		prevDlen = 0
	}
	overlay := b.overlay || create == createOverlay
	base, clen := b.chunk, b.clen
	f.mu.Unlock()

	sp := f.stagingPath(in.ino, idx)
	var fh *os.File
	var err error
	switch create {
	case createOverlay:
		// Sidecar first: a staging file without one would hide the base.
		if err = os.WriteFile(f.sidecarPath(in.ino, idx), nil, 0o600); err != nil {
			return eio(err)
		}
		if err = createSparse(sp, clen); err == nil {
			fh, err = os.OpenFile(sp, os.O_RDWR, 0o600)
		}
	case createFresh:
		fh, err = os.OpenFile(sp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	default:
		fh, err = os.OpenFile(sp, os.O_RDWR, 0o600)
	}
	if err == nil {
		_, err = fh.WriteAt(data, boff)
	}
	if fh != nil {
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return ioErr(err)
	}
	end := boff + int64(len(data))
	var spans []span
	if overlay {
		if boff > prevDlen {
			spans = append(spans, span{prevDlen, boff}) // gap reads zeros, not base
		}
		spans = append(spans, span{boff, end})
		if err := appendFile(f.sidecarPath(in.ino, idx), encodeSpans(spans...)); err != nil {
			return ioErr(err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if in.deleted {
		return os.ErrNotExist
	}
	switch create {
	case createOverlay:
		b.overlay, b.ext, b.dlen = true, nil, clen
	case createFresh:
		b.overlay, b.ext, b.dlen = false, nil, 0
	}
	if !b.dirty && b.stale {
		b.dlen = b.clen
	}
	b.dirty, b.stale = true, false
	for _, s := range spans {
		b.ext = b.ext.add(s.off, s.end)
	}
	b.dlen = max(b.dlen, end)
	b.gen++
	b.lastWrite = time.Now()
	f.dirty[b] = struct{}{}
	if create == createOverlay && !f.cache.has(base) {
		f.prefetchLocked(base)
	}
	return nil
}

// createSparse atomically creates path as a sparse file of the given length, so a
// crash never leaves an overlay staging file shorter than its logical length.
func createSparse(path string, size int64) error {
	tmp := path + ".tmp"
	fh, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = fh.Truncate(size)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func ioErr(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return errno(syscall.ENOSPC)
	}
	return eio(err)
}

// --- truncate -------------------------------------------------------------------

// truncate implements SetAttr with a Size. Caller holds in.dataMu exclusively.
func (f *FS) truncate(in *inode, newSize int64, s fsapi.SetAttr) (fsapi.Attr, error) {
	if newSize > maxFileSize {
		return fsapi.Attr{}, errFBig
	}
	const (
		partNone = iota
		partTrim
		partOverlay
	)
	f.mu.Lock()
	if in.deleted {
		f.mu.Unlock()
		return fsapi.Attr{}, os.ErrNotExist
	}
	oldSize := in.size
	var drop []*block
	var part *block
	partMode := partNone
	rem := newSize % f.bs
	if newSize < oldSize {
		for idx, b := range in.blocks {
			if idx*f.bs >= newSize {
				drop = append(drop, b)
			}
		}
		if b := in.blocks[newSize/f.bs]; rem != 0 && b != nil {
			switch {
			case (b.dirty || b.stale) && b.dlen > rem:
				part, partMode = b, partTrim
			case !b.dirty && !b.stale && b.hasChunk && b.clen > rem:
				part, partMode = b, partOverlay
			}
		}
	}
	f.mu.Unlock()

	// File changes first: after a crash, staging must never extend past the size
	// in the index (recovery grows sizes to cover staging files).
	for _, b := range drop {
		os.Remove(f.stagingPath(in.ino, b.idx))
		os.Remove(f.sidecarPath(in.ino, b.idx))
	}
	switch partMode {
	case partTrim:
		if err := os.Truncate(f.stagingPath(in.ino, part.idx), rem); err != nil {
			return fsapi.Attr{}, ioErr(err)
		}
	case partOverlay:
		if err := os.WriteFile(f.sidecarPath(in.ino, part.idx), nil, 0o600); err != nil {
			return fsapi.Attr{}, ioErr(err)
		}
		if err := createSparse(f.stagingPath(in.ino, part.idx), rem); err != nil {
			return fsapi.Attr{}, ioErr(err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if in.deleted {
		return fsapi.Attr{}, os.ErrNotExist
	}
	deltas := map[crypt.ID]int64{}
	for _, b := range drop {
		if b.hasChunk {
			deltas[b.chunk]--
		}
	}
	eff := f.planRefs(deltas)
	now := time.Now().UnixNano()
	sMode, sM, sC, sA, sSize := in.mode, in.mtime, in.ctime, in.atime, in.size
	f.applySetAttr(in, s, now)
	if newSize != oldSize && s.Mtime == nil {
		in.mtime = now
	}
	in.size = newSize
	w := f.begin()
	f.writeAttrs(w, in)
	if len(drop) > 0 {
		w.do(f.st.delBlocksFrom, int64(in.ino), (newSize+f.bs-1)/f.bs)
	}
	f.execRefs(w, eff)
	if err := w.commit(); err != nil {
		in.mode, in.mtime, in.ctime, in.atime, in.size = sMode, sM, sC, sA, sSize
		return fsapi.Attr{}, eio(err)
	}
	f.applyRefs(eff)
	for _, b := range drop {
		delete(in.blocks, b.idx)
		delete(f.dirty, b)
	}
	if part != nil && blockLive(part) {
		switch partMode {
		case partTrim:
			part.dirty, part.stale = true, false
		case partOverlay:
			part.dirty, part.overlay, part.ext = true, true, nil
			if !f.cache.has(part.chunk) {
				f.prefetchLocked(part.chunk)
			}
		}
		part.dlen = rem
		part.gen++
		part.lastWrite = time.Now()
		f.dirty[part] = struct{}{}
	}
	f.usedBytes += newSize - oldSize
	f.clearMetaDirty(in)
	f.changeSeq++
	return f.attrLocked(in), nil
}

// --- read path ------------------------------------------------------------------

const (
	viewZero = iota
	viewChunk
	viewStaging
	viewOverlay
)

type blockView struct {
	kind  int
	idx   int64
	chunk crypt.ID
	clen  int64
	dlen  int64
	ext   extents
}

func (f *FS) viewLocked(b *block, idx int64) blockView {
	v := blockView{idx: idx}
	switch {
	case b == nil:
		v.kind = viewZero
	case b.dirty && b.overlay:
		v.kind, v.chunk, v.clen, v.dlen, v.ext = viewOverlay, b.chunk, b.clen, b.dlen, b.ext.clone()
	case b.dirty:
		v.kind, v.dlen = viewStaging, b.dlen
	case b.stale:
		v.kind, v.dlen = viewStaging, b.clen
	case b.hasChunk:
		v.kind, v.chunk, v.clen = viewChunk, b.chunk, b.clen
	default:
		v.kind = viewZero
	}
	return v
}

func (f *FS) ReadAt(ino fsapi.Ino, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errInval
	}
	in, err := f.fileInode(ino)
	if err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	var have map[crypt.ID][]byte
	for attempt := 0; ; attempt++ {
		in.dataMu.RLock()
		n, need, err := f.readLocked(in, p, off, have)
		in.dataMu.RUnlock()
		if err != nil {
			return 0, err
		}
		if len(need) == 0 {
			f.readAheadAfter(in, off, n)
			if n < len(p) {
				return n, io.EOF
			}
			return n, nil
		}
		if attempt >= 4 {
			return 0, eio(errors.New("read kept missing chunks"))
		}
		// Fetch outside the data lock so writers never wait on the network.
		if have == nil {
			have = map[crypt.ID][]byte{}
		}
		var g errgroup.Group
		g.SetLimit(8)
		res := make([][]byte, len(need))
		for i, n := range need {
			g.Go(func() error {
				b, err := f.fetchChunk(n.id)
				res[i] = b
				return err
			})
		}
		if err := g.Wait(); err != nil && !errors.Is(err, errChunkGone) {
			return 0, eio(err)
		}
		for i, n := range need {
			if res[i] != nil {
				have[n.id] = res[i]
			}
		}
	}
}

type chunkNeed struct {
	id   crypt.ID
	clen int64
}

// readLocked fills p from the current block states. Chunks that are neither in
// have nor in the cache are returned in need (p is then incomplete). Caller holds
// in.dataMu (shared).
func (f *FS) readLocked(in *inode, p []byte, off int64, have map[crypt.ID][]byte) (int, []chunkNeed, error) {
	f.mu.Lock()
	if in.deleted {
		f.mu.Unlock()
		return 0, nil, os.ErrNotExist
	}
	size := in.size
	if off >= size {
		f.mu.Unlock()
		return 0, nil, nil
	}
	end := min(off+int64(len(p)), size)
	first, last := off/f.bs, (end-1)/f.bs
	views := make([]blockView, 0, last-first+1)
	for idx := first; idx <= last; idx++ {
		views = append(views, f.viewLocked(in.blocks[idx], idx))
	}
	f.mu.Unlock()

	var need []chunkNeed
	addNeed := func(id crypt.ID, clen int64) {
		for _, n := range need {
			if n.id == id {
				return
			}
		}
		need = append(need, chunkNeed{id, clen})
	}
	for _, v := range views {
		s := max(off, v.idx*f.bs)
		e := min(end, (v.idx+1)*f.bs)
		dst := p[s-off : e-off]
		boff := s - v.idx*f.bs
		switch v.kind {
		case viewZero:
			clear(dst)
		case viewChunk:
			ok, err := f.readChunkInto(v.chunk, v.clen, dst, boff, have)
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				addNeed(v.chunk, v.clen)
			}
		case viewStaging:
			if err := f.readStagingInto(in.ino, v.idx, dst, boff, v.dlen); err != nil {
				return 0, nil, err
			}
		case viewOverlay:
			clear(dst)
			lim := min(boff+int64(len(dst)), v.dlen)
			var rerr error
			v.ext.pieces(boff, lim, func(a, b int64, covered bool) {
				if rerr != nil {
					return
				}
				part := dst[a-boff : b-boff]
				if covered {
					rerr = f.readStagingInto(in.ino, v.idx, part, a, v.dlen)
					return
				}
				ok, err := f.readChunkInto(v.chunk, v.clen, part, a, have)
				if err != nil {
					rerr = err
				} else if !ok {
					addNeed(v.chunk, v.clen)
				}
			})
			if rerr != nil {
				return 0, nil, rerr
			}
		}
	}
	return int(end - off), need, nil
}

// readChunkInto copies chunk bytes [boff, boff+len(dst)) into dst (zeros past the
// chunk's end). It returns false if the chunk is not available locally.
func (f *FS) readChunkInto(id crypt.ID, clen int64, dst []byte, boff int64, have map[crypt.ID][]byte) (bool, error) {
	k := int(max(0, min(int64(len(dst)), clen-boff)))
	clear(dst[k:])
	if k == 0 {
		return true, nil
	}
	if b, ok := have[id]; ok {
		copy(dst[:k], b[boff:])
		return true, nil
	}
	return f.cache.readAt(id, clen, dst[:k], boff), nil
}

// readStagingInto reads staging bytes [boff, boff+len(dst)) of a dirty block whose
// logical length is dlen; everything past dlen (or past the file) reads as zero.
func (f *FS) readStagingInto(ino fsapi.Ino, idx int64, dst []byte, boff, dlen int64) error {
	k := int(max(0, min(int64(len(dst)), dlen-boff)))
	clear(dst[k:])
	if k == 0 {
		return nil
	}
	fh, err := os.Open(f.stagingPath(ino, idx))
	if err != nil {
		return eio(err)
	}
	defer fh.Close()
	n, err := fh.ReadAt(dst[:k], boff)
	if err != nil && err != io.EOF {
		return eio(err)
	}
	clear(dst[n:k])
	return nil
}

// readAheadAfter prefetches the blocks after a sequential read.
func (f *FS) readAheadAfter(in *inode, off int64, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seq := off == in.readEnd
	in.readEnd = off + int64(n)
	if !seq || n == 0 {
		return
	}
	last := (off + int64(n) - 1) / f.bs
	for idx := last + 1; idx <= last+readAhead; idx++ {
		b := in.blocks[idx]
		if b != nil && b.hasChunk && !b.dirty && !b.stale && !f.cache.has(b.chunk) {
			f.prefetchLocked(b.chunk)
		}
	}
}

// --- fsync ----------------------------------------------------------------------

// Fsync makes ino's dirty data and metadata durable locally (not uploaded). It uses
// fsync(2), not F_FULLFSYNC, matching SQLite's default durability on macOS.
func (f *FS) Fsync(ino fsapi.Ino) error {
	f.mu.Lock()
	in, err := f.getLocked(ino)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if in.mode.IsRegular() {
		in.dataMu.RLock()
		f.mu.Lock()
		type fb struct {
			idx     int64
			overlay bool
		}
		var bs []fb
		for idx, b := range in.blocks {
			if b.dirty || b.stale {
				bs = append(bs, fb{idx, b.overlay})
			}
		}
		f.mu.Unlock()
		var ferr error
		for _, b := range bs {
			if err := fsyncPath(f.stagingPath(in.ino, b.idx)); err != nil && ferr == nil {
				ferr = err
			}
			if b.overlay {
				if err := fsyncPath(f.sidecarPath(in.ino, b.idx)); err != nil && ferr == nil {
					ferr = err
				}
			}
		}
		if len(bs) > 0 {
			if err := fsyncPath(f.stagingDir); err != nil && ferr == nil {
				ferr = err
			}
		}
		in.dataMu.RUnlock()
		if ferr != nil {
			return eio(ferr)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushMetaLocked()
}

func fsyncPath(path string) error {
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer fh.Close()
	return fsyncFile(fh)
}

func fsyncFile(fh *os.File) error {
	sc, err := fh.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := sc.Control(func(fd uintptr) { serr = syscall.Fsync(int(fd)) }); err != nil {
		return err
	}
	return serr
}

// --- crash recovery -------------------------------------------------------------

// recoverStaging turns every staging file into a dirty block again. Called by Open
// before any worker runs.
func (f *FS) recoverStaging() error {
	ents, err := os.ReadDir(f.stagingDir)
	if err != nil {
		return fmt.Errorf("vfs: read staging: %w", err)
	}
	sidecars := map[string]bool{}
	type key struct {
		ino fsapi.Ino
		idx int64
	}
	var files []key
	for _, e := range ents {
		name := e.Name()
		if base, ok := strings.CutSuffix(name, ".ext"); ok {
			sidecars[base] = true
			continue
		}
		a, b, ok := strings.Cut(name, "-")
		ino, err1 := strconv.ParseUint(a, 10, 64)
		idx, err2 := strconv.ParseInt(b, 10, 64)
		if !ok || err1 != nil || err2 != nil || idx < 0 {
			os.Remove(f.stagingDir + "/" + name)
			continue
		}
		files = append(files, key{fsapi.Ino(ino), idx})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range files {
		sp := f.stagingPath(k.ino, k.idx)
		base := fmt.Sprintf("%d-%d", k.ino, k.idx)
		hasSide := sidecars[base]
		delete(sidecars, base)
		in := f.inodes[k.ino]
		st, err := os.Stat(sp)
		if in == nil || !in.mode.IsRegular() || err != nil {
			os.Remove(sp)
			os.Remove(f.sidecarPath(k.ino, k.idx))
			continue
		}
		b := in.blocks[k.idx]
		if b == nil {
			if st.Size() == 0 {
				os.Remove(sp)
				os.Remove(f.sidecarPath(k.ino, k.idx))
				continue
			}
			b = &block{in: in, idx: k.idx}
			in.blocks[k.idx] = b
		}
		b.dirty = true
		b.dlen = st.Size()
		b.gen = 1
		if hasSide && b.hasChunk {
			ext, err := readSidecar(f.sidecarPath(k.ino, k.idx))
			if err != nil {
				return fmt.Errorf("vfs: read sidecar: %w", err)
			}
			b.overlay, b.ext = true, ext
		} else if hasSide {
			os.Remove(f.sidecarPath(k.ino, k.idx))
		}
		f.dirty[b] = struct{}{}
		if end := k.idx*f.bs + b.dlen; end > in.size {
			f.usedBytes += end - in.size
			in.size = end
			if !in.metaDirty {
				in.metaDirty = true
				f.metaDirty[in] = struct{}{}
			}
		}
	}
	for base := range sidecars {
		os.Remove(f.stagingDir + "/" + base + ".ext")
	}
	if len(f.dirty) > 0 {
		f.log.Info("vfs: recovered dirty blocks from staging", "blocks", len(f.dirty))
	}
	return f.flushMetaLocked()
}
