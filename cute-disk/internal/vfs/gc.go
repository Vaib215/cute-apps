package vfs

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/pack"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

type gcMove struct {
	id      crypt.ID
	oldPack int64
	e       pack.Entry
}

// gc rewrites the live chunks of packs that are less than 50% live into new
// packs. Sealed chunks are copied as-is (after verifying them), so nothing is
// re-encrypted. The old packs are queued for deletion after the next snapshot.
// Runs on the uploader goroutine.
func (f *FS) gc(ctx context.Context) error {
	type cand struct {
		id     int64
		ref    remote.Ref
		size   int64
		live   int64
		chunks []gcMove
		lens   []int64
		offs   []int64
	}
	f.mu.Lock()
	byID := map[int64]*cand{}
	var cands []*cand
	for _, p := range f.packs {
		if p.size > 0 && p.live*2 < p.size {
			c := &cand{id: p.id, ref: p.ref, size: p.size, live: p.live}
			byID[p.id] = c
			cands = append(cands, c)
		}
	}
	for id, ch := range f.chunks {
		if c := byID[ch.pack]; c != nil {
			c.chunks = append(c.chunks, gcMove{id: id, oldPack: ch.pack})
			c.offs = append(c.offs, ch.off)
			c.lens = append(c.lens, ch.len)
		}
	}
	f.mu.Unlock()
	if len(cands) == 0 {
		return nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].live < cands[j].live })

	var bld *pack.Builder
	var moved []gcMove
	var done []int64
	flush := func() error {
		var ref remote.Ref
		var size int64
		if bld != nil && bld.Len() > 0 {
			blob, _ := bld.Finish()
			var err error
			if ref, err = f.putRetry(ctx, "pack", blob); err != nil {
				return err
			}
			size = int64(len(blob))
		}
		f.commitGC(ref, size, moved, done)
		bld, moved, done = nil, nil, nil
		return nil
	}
	for _, c := range cands {
		var blob []byte
		if len(c.chunks) > 0 {
			var err error
			if blob, err = f.rem.Get(ctx, c.ref, 0, c.size); err != nil {
				return fmt.Errorf("vfs: gc: read pack %s: %w", c.ref, err)
			}
		}
		for i, m := range c.chunks {
			off, n := c.offs[i], c.lens[i]
			if off < 0 || n < crypt.Overhead || off+n > int64(len(blob)) {
				return fmt.Errorf("vfs: gc: chunk %s out of range in pack %s", m.id, c.ref)
			}
			sealed := append([]byte(nil), blob[off:off+n]...)
			if _, err := f.keys.Open(sealed, m.id[:]); err != nil {
				return fmt.Errorf("vfs: gc: chunk %s in pack %s: %w", m.id, c.ref, err)
			}
			if bld == nil {
				bld = pack.NewBuilder(f.keys)
			}
			m.e = bld.Add(m.id, sealed)
			moved = append(moved, m)
		}
		done = append(done, c.id)
		if bld != nil && bld.Size() >= f.packTarget {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// commitGC points moved chunks at the new pack and retires fully-moved packs.
func (f *FS) commitGC(ref remote.Ref, size int64, moved []gcMove, done []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pid := f.nextPack
	packLive := map[int64]int64{}
	liveOf := func(p int64) int64 {
		if v, ok := packLive[p]; ok {
			return v
		}
		if pk := f.packs[p]; pk != nil {
			return pk.live
		}
		return 0
	}
	var live int64
	var upd []gcMove
	for _, m := range moved {
		c := f.chunks[m.id]
		if c == nil || c.pack != m.oldPack {
			continue // died (or moved) meanwhile
		}
		upd = append(upd, m)
		live += m.e.Len
		packLive[m.oldPack] = liveOf(m.oldPack) - c.len
	}
	for _, p := range done {
		packLive[p] = liveOf(p)
	}
	w := f.begin()
	now := time.Now().UnixNano()
	if ref != "" {
		if live > 0 {
			w.do(f.st.insPack, pid, string(ref), size, live, now)
		} else {
			w.do(f.st.insPending, string(ref), f.snapEpoch)
		}
	}
	for _, m := range upd {
		w.do(f.st.updChunkLoc, pid, m.e.Off, m.e.Len, m.id[:])
	}
	for p, l := range packLive {
		pk := f.packs[p]
		if pk == nil {
			continue
		}
		if l <= 0 {
			w.do(f.st.delPack, p)
			w.do(f.st.insPending, string(pk.ref), f.snapEpoch)
		} else {
			w.do(f.st.updPackLive, l, p)
		}
	}
	if err := w.commit(); err != nil {
		f.lastErr = "gc commit: " + err.Error()
		f.log.Error("vfs: gc commit", "err", err)
		return
	}
	if ref != "" {
		if live > 0 {
			f.packs[pid] = &packInfo{id: pid, ref: ref, size: size, live: live, created: now}
			f.nextPack++
		} else {
			f.pendingDel = append(f.pendingDel, pendingDelete{ref, f.snapEpoch})
		}
	}
	for _, m := range upd {
		c := f.chunks[m.id]
		c.pack, c.off, c.len = pid, m.e.Off, m.e.Len
	}
	for p, l := range packLive {
		pk := f.packs[p]
		if pk == nil {
			continue
		}
		if l <= 0 {
			f.pendingDel = append(f.pendingDel, pendingDelete{pk.ref, f.snapEpoch})
			delete(f.packs, p)
		} else {
			pk.live = l
		}
	}
	f.changeSeq++
}
