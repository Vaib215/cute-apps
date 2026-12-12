package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/pack"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

const (
	reqSync = iota
	reqGC
)

type request struct {
	ctx  context.Context
	kind int
	done chan error
}

type waiter struct {
	b   *block
	gen uint64
}

type pendingChunk struct {
	entry   pack.Entry
	plain   int64
	waiters []waiter
}

// uploaderState is owned by the uploader goroutine (fields read under mu where
// they interact with blocks).
type uploaderState struct {
	builder     *pack.Builder // nil until the first chunk of a pack
	pending     map[crypt.ID]*pendingChunk
	lastAdd     time.Time
	lastSnapTry time.Time
}

func (u *uploaderState) reset(*crypt.Keys) {
	u.builder = nil
	u.pending = map[crypt.ID]*pendingChunk{}
}

// SyncNow uploads every dirty block, seals the current pack and writes an index
// snapshot. It returns when done, or with ctx's error (the work continues in the
// background either way and no data is dropped).
func (f *FS) SyncNow(ctx context.Context) error {
	return f.request(ctx, reqSync)
}

// GC repacks packs that are less than half live, then snapshots so the old packs
// can be deleted remotely.
func (f *FS) GC(ctx context.Context) error {
	return f.request(ctx, reqGC)
}

func (f *FS) request(ctx context.Context, kind int) error {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return ErrClosed
	}
	r := request{ctx: ctx, kind: kind, done: make(chan error, 1)}
	select {
	case f.reqs <- r:
	case <-ctx.Done():
		return ctx.Err()
	case <-f.ctx.Done():
		return ErrClosed
	}
	return <-r.done
}

func (f *FS) tickInterval() time.Duration {
	d := min(f.flushIdle, f.packIdle) / 4
	return min(max(d, 5*time.Millisecond), time.Second)
}

func (f *FS) runUploader() {
	defer f.wg.Done()
	defer f.dropPending()
	f.up.lastSnapTry = time.Now()
	t := time.NewTicker(f.tickInterval())
	defer t.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case r := <-f.reqs:
			r.done <- f.serve(r)
		case <-t.C:
			if _, err := f.uploadRound(f.ctx, false); err != nil {
				continue
			}
			if time.Since(f.up.lastSnapTry) >= f.snapEvery {
				f.up.lastSnapTry = time.Now()
				if err := f.snapshot(f.ctx); err != nil && f.ctx.Err() == nil {
					f.log.Error("vfs: snapshot", "err", err)
					f.setErr(fmt.Errorf("snapshot: %w", err))
				}
			}
		}
	}
}

func (f *FS) serve(r request) error {
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	wrap := func(err error) error {
		if err != nil && r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		if err != nil && f.ctx.Err() != nil {
			return ErrClosed
		}
		return err
	}
	switch r.kind {
	case reqSync:
		f.mu.Lock()
		err := f.flushMetaLocked()
		f.mu.Unlock()
		if err != nil {
			return err
		}
		var blockErr error
		for pass := 0; pass < 4; pass++ {
			if blockErr, err = f.uploadRound(ctx, true); err != nil {
				return wrap(err)
			}
			f.mu.Lock()
			left := len(f.dirty)
			f.mu.Unlock()
			if left == 0 {
				blockErr = nil
				break
			}
		}
		if blockErr != nil {
			return blockErr
		}
		f.up.lastSnapTry = time.Now()
		return wrap(f.snapshot(ctx))
	case reqGC:
		if err := f.gc(ctx); err != nil {
			return wrap(err)
		}
		return wrap(f.snapshot(ctx))
	}
	return errors.New("vfs: unknown request")
}

// uploadRound stages eligible dirty blocks into the pack builder, uploading packs
// as they fill. err is fatal for the round (ctx cancelled); blockErr reports blocks
// that could not be staged (they stay dirty).
func (f *FS) uploadRound(ctx context.Context, force bool) (blockErr, err error) {
	now := time.Now()
	f.mu.Lock()
	var cands []*block
	for b := range f.dirty {
		if !b.queued && (force || now.Sub(b.lastWrite) >= f.flushIdle) {
			cands = append(cands, b)
		}
	}
	f.mu.Unlock()
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].in.ino != cands[j].in.ino {
			return cands[i].in.ino < cands[j].in.ino
		}
		return cands[i].idx < cands[j].idx
	})
	for _, b := range cands {
		if err := ctx.Err(); err != nil {
			f.dropPending()
			return nil, err
		}
		if e := f.stageBlock(b); e != nil {
			if ctx.Err() != nil {
				f.dropPending()
				return nil, ctx.Err()
			}
			f.log.Error("vfs: stage block", "ino", b.in.ino, "idx", b.idx, "err", e)
			f.setErr(e)
			blockErr = e
		}
		if f.up.builder != nil && f.up.builder.Size() >= f.packTarget {
			if err := f.flushPack(ctx); err != nil {
				return nil, err
			}
		}
	}
	if f.up.builder != nil && f.up.builder.Len() > 0 && (force || time.Since(f.up.lastAdd) >= f.packIdle) {
		if err := f.flushPack(ctx); err != nil {
			return nil, err
		}
	}
	return blockErr, nil
}

// stageBlock chunks one dirty block: merges an overlay base, reads the staging
// file, and either commits it against an existing chunk (dedup) or seals it into
// the current pack.
func (f *FS) stageBlock(b *block) error {
	in := b.in
	f.mu.Lock()
	ok := blockLive(b) && b.dirty && !b.queued
	ov, base, clen := b.overlay, b.chunk, b.clen
	needBase := ov && !b.ext.covers(0, min(b.dlen, b.clen))
	f.mu.Unlock()
	if !ok {
		return nil
	}
	if ov {
		var plain []byte
		var err error
		if needBase { // a fully rewritten block needs no download
			plain, err = f.chunkPlain(base, clen)
		}
		if err != nil {
			if errors.Is(err, errChunkGone) {
				return nil // block changed underneath us; next round
			}
			return fmt.Errorf("vfs: fetch base of block %d/%d: %w", in.ino, b.idx, err)
		}
		in.dataMu.Lock()
		err = f.mergeOverlay(b, base, plain)
		in.dataMu.Unlock()
		if err != nil {
			return err
		}
	}

	in.dataMu.RLock()
	f.mu.Lock()
	ok = blockLive(b) && b.dirty && !b.overlay && !b.queued
	gen, dlen := b.gen, b.dlen
	f.mu.Unlock()
	if !ok {
		in.dataMu.RUnlock()
		return nil
	}
	data := make([]byte, dlen)
	err := readFull(f.stagingPath(in.ino, b.idx), data)
	in.dataMu.RUnlock()
	if err != nil {
		return eio(err)
	}
	id := f.keys.ChunkID(data)

	f.mu.Lock()
	if !blockLive(b) || b.gen != gen || !b.dirty || b.overlay {
		f.mu.Unlock()
		return nil
	}
	if c := f.chunks[id]; c != nil {
		// Dedup against a committed chunk: commit right away.
		deltas := map[crypt.ID]int64{id: 1}
		if b.hasChunk {
			deltas[b.chunk]--
		}
		eff := f.planRefs(deltas)
		w := f.begin()
		w.do(f.st.upsBlock, int64(in.ino), b.idx, id[:])
		f.execRefs(w, eff)
		f.flushMetaTx(w)
		if err := w.commit(); err != nil {
			f.mu.Unlock()
			return eio(err)
		}
		f.metaFlushed()
		f.applyRefs(eff)
		f.markClean(b, id, c.plainLen())
		f.changeSeq++
		f.mu.Unlock()
		f.finalizeStaging(b, id)
		return nil
	}
	b.queued = true
	if pc := f.up.pending[id]; pc != nil {
		pc.waiters = append(pc.waiters, waiter{b, gen})
		f.mu.Unlock()
		return nil
	}
	f.mu.Unlock()
	sealed := f.keys.Seal(data, id[:])
	if f.up.builder == nil {
		f.up.builder = pack.NewBuilder(f.keys)
	}
	e := f.up.builder.Add(id, sealed)
	f.mu.Lock()
	f.up.pending[id] = &pendingChunk{entry: e, plain: dlen, waiters: []waiter{{b, gen}}}
	f.mu.Unlock()
	f.up.lastAdd = time.Now()
	f.uploading.Store(f.up.builder.Size())
	return nil
}

func readFull(path string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	n, err := fh.ReadAt(data, 0)
	if err != nil && err != io.EOF {
		return err
	}
	clear(data[n:])
	return nil
}

// mergeOverlay fills the parts of an overlay block's staging file not yet written
// with the base chunk's bytes, making staging the complete content. Caller holds
// b.in.dataMu exclusively.
func (f *FS) mergeOverlay(b *block, base crypt.ID, plain []byte) error {
	in := b.in
	f.mu.Lock()
	ok := blockLive(b) && b.dirty && b.overlay && b.chunk == base
	ext, dlen, clen := b.ext.clone(), b.dlen, b.clen
	f.mu.Unlock()
	if !ok || (plain == nil && !ext.covers(0, min(dlen, clen))) {
		return nil
	}
	fh, err := os.OpenFile(f.stagingPath(in.ino, b.idx), os.O_RDWR, 0)
	if err != nil {
		return eio(err)
	}
	var werr error
	ext.pieces(0, min(dlen, int64(len(plain))), func(a, e int64, covered bool) {
		if !covered && werr == nil {
			_, werr = fh.WriteAt(plain[a:e], a)
		}
	})
	if werr == nil {
		werr = fsyncFile(fh) // before dropping the sidecar that says where the holes are
	}
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return ioErr(werr)
	}
	os.Remove(f.sidecarPath(in.ino, b.idx))
	f.mu.Lock()
	b.overlay, b.ext = false, nil
	f.mu.Unlock()
	return nil
}

// markClean records that b's content is now committed as chunk id. The staging
// file is left in place (stale) until finalizeStaging moves it. Caller holds mu.
func (f *FS) markClean(b *block, id crypt.ID, clen int64) {
	b.chunk, b.hasChunk, b.clen = id, true, clen
	b.dirty, b.overlay, b.ext = false, false, nil
	b.stale, b.dlen = true, clen
	delete(f.dirty, b)
}

// finalizeStaging moves a committed block's staging file into the read cache,
// unless the block was written again meanwhile.
func (f *FS) finalizeStaging(b *block, id crypt.ID) {
	in := b.in
	in.dataMu.Lock()
	defer in.dataMu.Unlock()
	f.mu.Lock()
	ok := blockLive(b) && b.stale && b.chunk == id
	if ok {
		b.stale = false
	}
	clen := b.clen
	f.mu.Unlock()
	if !ok {
		return
	}
	if err := f.cache.adopt(id, f.stagingPath(in.ino, b.idx), clen); err != nil {
		f.log.Warn("vfs: move staging to cache", "err", err)
		os.Remove(f.stagingPath(in.ino, b.idx))
	}
}

// flushPack seals the current builder, uploads it and commits its chunks.
func (f *FS) flushPack(ctx context.Context) error {
	bld := f.up.builder
	if bld == nil || bld.Len() == 0 {
		return nil
	}
	blob, entries := bld.Finish()
	f.up.builder = nil
	f.uploading.Store(int64(len(blob)))
	ref, err := f.putRetry(ctx, "pack", blob)
	if err != nil {
		f.dropPending()
		return err
	}
	f.commitPack(ref, int64(len(blob)), entries)
	f.uploading.Store(0)
	return nil
}

// dropPending forgets the builder; its blocks stay dirty and are re-staged later.
func (f *FS) dropPending() {
	f.mu.Lock()
	for _, pc := range f.up.pending {
		for _, w := range pc.waiters {
			w.b.queued = false
		}
	}
	f.up.pending = map[crypt.ID]*pendingChunk{}
	f.mu.Unlock()
	f.up.builder = nil
	f.uploading.Store(0)
}

func (f *FS) commitPack(ref remote.Ref, size int64, entries []pack.Entry) {
	type newChunk struct {
		e    pack.Entry
		refs int64
	}
	type commit struct {
		b     *block
		id    crypt.ID
		plain int64
	}
	f.mu.Lock()
	now := time.Now()
	pid := f.nextPack
	var news []newChunk
	var commits []commit
	deltas := map[crypt.ID]int64{}
	var live int64
	for _, e := range entries {
		pc := f.up.pending[e.ID]
		if pc == nil {
			continue
		}
		var n int64
		for _, w := range pc.waiters {
			w.b.queued = false
			if !blockLive(w.b) || w.b.gen != w.gen || !w.b.dirty || w.b.overlay {
				continue
			}
			n++
			commits = append(commits, commit{w.b, e.ID, pc.plain})
			if w.b.hasChunk {
				deltas[w.b.chunk]--
			}
		}
		if n > 0 {
			news = append(news, newChunk{e, n})
			live += e.Len
		}
	}
	f.up.pending = map[crypt.ID]*pendingChunk{}
	eff := f.planRefs(deltas)
	w := f.begin()
	if live > 0 {
		w.do(f.st.insPack, pid, string(ref), size, live, now.UnixNano())
	} else {
		w.do(f.st.insPending, string(ref), f.snapEpoch)
	}
	for _, nc := range news {
		w.do(f.st.insChunk, nc.e.ID[:], pid, nc.e.Off, nc.e.Len, nc.refs)
	}
	for _, c := range commits {
		w.do(f.st.upsBlock, int64(c.b.in.ino), c.b.idx, c.id[:])
	}
	f.execRefs(w, eff)
	f.flushMetaTx(w)
	if err := w.commit(); err != nil {
		f.lastErr = "index commit: " + err.Error()
		f.mu.Unlock()
		f.log.Error("vfs: commit pack", "ref", ref, "err", err)
		return // blocks stay dirty; the uploaded pack is orphaned
	}
	f.metaFlushed()
	if live > 0 {
		f.packs[pid] = &packInfo{id: pid, ref: ref, size: size, live: live, created: now.UnixNano()}
		f.nextPack++
	} else {
		f.pendingDel = append(f.pendingDel, pendingDelete{ref, f.snapEpoch})
	}
	for _, nc := range news {
		f.chunks[nc.e.ID] = &chunkInfo{pack: pid, off: nc.e.Off, len: nc.e.Len, refs: nc.refs}
	}
	f.applyRefs(eff)
	for _, c := range commits {
		f.markClean(c.b, c.id, c.plain)
	}
	f.changeSeq++
	f.lastUpload = now
	f.lastErr = ""
	f.mu.Unlock()
	for _, c := range commits {
		f.finalizeStaging(c.b, c.id)
	}
}

// putRetry uploads blob, retrying with exponential backoff until it succeeds or
// ctx is done.
func (f *FS) putRetry(ctx context.Context, name string, blob []byte) (remote.Ref, error) {
	delay := f.retryBase
	for {
		ref, err := f.rem.Put(ctx, name, bytes.NewReader(blob), int64(len(blob)))
		if err == nil {
			return ref, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		f.log.Warn("vfs: upload failed, retrying", "name", name, "err", err, "in", delay)
		f.setErr(fmt.Errorf("upload %s: %w", name, err))
		if err := sleepCtx(ctx, delay); err != nil {
			return "", err
		}
		delay = min(delay*2, 30*time.Second)
	}
}

// retry runs fn with the same backoff as putRetry.
func (f *FS) retry(ctx context.Context, what string, fn func() error) error {
	delay := f.retryBase
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f.log.Warn("vfs: remote call failed, retrying", "op", what, "err", err)
		f.setErr(fmt.Errorf("%s: %w", what, err))
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
