package vfs

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

const schemaVersion = "1"

// The blocks table only holds blocks that have a committed chunk (clean blocks and
// the base of overlay blocks). Dirtiness is represented by staging files.
const schema = `
CREATE TABLE IF NOT EXISTS inodes(
	ino INTEGER PRIMARY KEY,
	parent INTEGER NOT NULL,
	name TEXT NOT NULL,
	mode INTEGER NOT NULL,
	size INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL,
	ctime_ns INTEGER NOT NULL,
	atime_ns INTEGER NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	UNIQUE(parent, name));
CREATE TABLE IF NOT EXISTS blocks(
	ino INTEGER NOT NULL,
	idx INTEGER NOT NULL,
	chunk_id BLOB NOT NULL,
	PRIMARY KEY(ino, idx)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS chunks(
	id BLOB PRIMARY KEY,
	pack_id INTEGER NOT NULL,
	off INTEGER NOT NULL,
	len INTEGER NOT NULL,
	refcount INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS packs(
	id INTEGER PRIMARY KEY,
	ref TEXT NOT NULL,
	size INTEGER NOT NULL,
	live_bytes INTEGER NOT NULL,
	created_ns INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS pending_deletes(
	ref TEXT NOT NULL,
	epoch INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS meta(
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL);
`

type stmts struct {
	insInode, updAttrs, updName, delInode                   *sql.Stmt
	upsBlock, delBlocksIno, delBlocksFrom                   *sql.Stmt
	insChunk, updChunkRefs, updChunkLoc, delChunk           *sql.Stmt
	insPack, updPackLive, delPack, insPending, delPendingTo *sql.Stmt
	setMeta                                                 *sql.Stmt
}

func dsn(path string) string {
	return "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(0)"
}

func (f *FS) openDB(blockSize int64) error {
	path := filepath.Join(f.dataDir, "index.sqlite")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return fmt.Errorf("vfs: open index: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return fmt.Errorf("vfs: create schema: %w", err)
	}
	rdb, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		db.Close()
		return fmt.Errorf("vfs: open index: %w", err)
	}
	rdb.SetMaxOpenConns(1)
	f.db, f.rdb = db, rdb

	p := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var s *sql.Stmt
		s, err = db.Prepare(q)
		return s
	}
	f.st = stmts{
		insInode:      p(`INSERT INTO inodes(ino,parent,name,mode,size,mtime_ns,ctime_ns,atime_ns,target) VALUES(?,?,?,?,?,?,?,?,?)`),
		updAttrs:      p(`UPDATE inodes SET mode=?,size=?,mtime_ns=?,ctime_ns=?,atime_ns=? WHERE ino=?`),
		updName:       p(`UPDATE inodes SET parent=?,name=?,ctime_ns=? WHERE ino=?`),
		delInode:      p(`DELETE FROM inodes WHERE ino=?`),
		upsBlock:      p(`INSERT INTO blocks(ino,idx,chunk_id) VALUES(?,?,?) ON CONFLICT(ino,idx) DO UPDATE SET chunk_id=excluded.chunk_id`),
		delBlocksIno:  p(`DELETE FROM blocks WHERE ino=?`),
		delBlocksFrom: p(`DELETE FROM blocks WHERE ino=? AND idx>=?`),
		insChunk:      p(`INSERT INTO chunks(id,pack_id,off,len,refcount) VALUES(?,?,?,?,?)`),
		updChunkRefs:  p(`UPDATE chunks SET refcount=? WHERE id=?`),
		updChunkLoc:   p(`UPDATE chunks SET pack_id=?,off=?,len=? WHERE id=?`),
		delChunk:      p(`DELETE FROM chunks WHERE id=?`),
		insPack:       p(`INSERT INTO packs(id,ref,size,live_bytes,created_ns) VALUES(?,?,?,?,?)`),
		updPackLive:   p(`UPDATE packs SET live_bytes=? WHERE id=?`),
		delPack:       p(`DELETE FROM packs WHERE id=?`),
		insPending:    p(`INSERT INTO pending_deletes(ref,epoch) VALUES(?,?)`),
		delPendingTo:  p(`DELETE FROM pending_deletes WHERE epoch<=?`),
		setMeta:       p(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`),
	}
	if err != nil {
		db.Close()
		rdb.Close()
		return fmt.Errorf("vfs: prepare: %w", err)
	}

	// Block size is fixed at creation.
	var bsStr string
	switch err := db.QueryRow(`SELECT value FROM meta WHERE key='block_size'`).Scan(&bsStr); err {
	case nil:
		f.bs, err = strconv.ParseInt(bsStr, 10, 64)
		if err != nil || f.bs <= 0 {
			return fmt.Errorf("vfs: bad block_size %q in index", bsStr)
		}
	case sql.ErrNoRows:
		f.bs = blockSize
		if f.bs <= 0 {
			f.bs = DefaultBlockSize
		}
		now := time.Now().UnixNano()
		w := f.begin()
		w.do(f.st.setMeta, "block_size", strconv.FormatInt(f.bs, 10))
		w.do(f.st.setMeta, "schema", schemaVersion)
		w.do(f.st.setMeta, "next_ino", "2")
		w.do(f.st.setMeta, "snap_epoch", "0")
		w.do(f.st.insInode, int64(fsapi.RootIno), int64(fsapi.RootIno), "", uint32(os.ModeDir|0o755), 0, now, now, now, "")
		if err := w.commit(); err != nil {
			return fmt.Errorf("vfs: init index: %w", err)
		}
	default:
		return fmt.Errorf("vfs: read index: %w", err)
	}
	return nil
}

// wtx is a write transaction that remembers its first error.
type wtx struct {
	tx  *sql.Tx
	err error
}

func (f *FS) begin() *wtx {
	tx, err := f.db.Begin()
	return &wtx{tx: tx, err: err}
}

func (w *wtx) do(st *sql.Stmt, args ...any) {
	if w.err != nil {
		return
	}
	_, w.err = w.tx.Stmt(st).Exec(args...)
}

func (w *wtx) commit() error {
	if w.err != nil {
		if w.tx != nil {
			w.tx.Rollback()
		}
		return w.err
	}
	return w.tx.Commit()
}

// load reads the whole index into memory.
func (f *FS) load() error {
	meta := map[string]string{}
	rows, err := f.db.Query(`SELECT key, value FROM meta`)
	if err != nil {
		return fmt.Errorf("vfs: load meta: %w", err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load meta: %w", err)
		}
		meta[k] = v
	}
	rows.Close()
	if n, err := strconv.ParseUint(meta["next_ino"], 10, 64); err == nil && n > 1 {
		f.nextIno = fsapi.Ino(n)
	}
	f.snapEpoch, _ = strconv.ParseInt(meta["snap_epoch"], 10, 64)
	f.snapRef = remote.Ref(meta["snap_ref"])
	f.snapPtr = remote.Ref(meta["snap_ptr"])

	rows, err = f.db.Query(`SELECT ino,parent,name,mode,size,mtime_ns,ctime_ns,atime_ns,target FROM inodes`)
	if err != nil {
		return fmt.Errorf("vfs: load inodes: %w", err)
	}
	for rows.Next() {
		in := &inode{}
		var ino, parent int64
		var mode uint32
		if err := rows.Scan(&ino, &parent, &in.name, &mode, &in.size, &in.mtime, &in.ctime, &in.atime, &in.target); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load inodes: %w", err)
		}
		in.ino, in.parent, in.mode = fsapi.Ino(ino), fsapi.Ino(parent), os.FileMode(mode)
		if in.isDir() {
			in.children = map[string]*inode{}
		} else if in.mode.IsRegular() {
			in.blocks = map[int64]*block{}
			f.usedBytes += in.size
		}
		f.inodes[in.ino] = in
		if in.ino >= f.nextIno {
			f.nextIno = in.ino + 1
		}
	}
	rows.Close()
	if f.inodes[fsapi.RootIno] == nil {
		return fmt.Errorf("vfs: index has no root inode")
	}
	for _, in := range f.inodes {
		if in.ino == fsapi.RootIno {
			continue
		}
		p := f.inodes[in.parent]
		if p == nil || !p.isDir() {
			f.log.Warn("vfs: orphan inode in index", "ino", in.ino, "parent", in.parent)
			continue
		}
		p.children[in.name] = in
		if in.isDir() {
			p.nsubdirs++
		}
	}

	rows, err = f.db.Query(`SELECT id,ref,size,live_bytes,created_ns FROM packs`)
	if err != nil {
		return fmt.Errorf("vfs: load packs: %w", err)
	}
	for rows.Next() {
		p := &packInfo{}
		var ref string
		if err := rows.Scan(&p.id, &ref, &p.size, &p.live, &p.created); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load packs: %w", err)
		}
		p.ref = remote.Ref(ref)
		f.packs[p.id] = p
		if p.id >= f.nextPack {
			f.nextPack = p.id + 1
		}
	}
	rows.Close()

	rows, err = f.db.Query(`SELECT id,pack_id,off,len,refcount FROM chunks`)
	if err != nil {
		return fmt.Errorf("vfs: load chunks: %w", err)
	}
	for rows.Next() {
		c := &chunkInfo{}
		var id []byte
		if err := rows.Scan(&id, &c.pack, &c.off, &c.len, &c.refs); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load chunks: %w", err)
		}
		var cid crypt.ID
		copy(cid[:], id)
		f.chunks[cid] = c
	}
	rows.Close()

	rows, err = f.db.Query(`SELECT ino,idx,chunk_id FROM blocks`)
	if err != nil {
		return fmt.Errorf("vfs: load blocks: %w", err)
	}
	for rows.Next() {
		var ino, idx int64
		var id []byte
		if err := rows.Scan(&ino, &idx, &id); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load blocks: %w", err)
		}
		in := f.inodes[fsapi.Ino(ino)]
		var cid crypt.ID
		copy(cid[:], id)
		c := f.chunks[cid]
		if in == nil || in.blocks == nil || c == nil {
			f.log.Warn("vfs: dangling block in index", "ino", ino, "idx", idx)
			continue
		}
		in.blocks[idx] = &block{in: in, idx: idx, chunk: cid, hasChunk: true, clen: c.plainLen()}
	}
	rows.Close()

	rows, err = f.db.Query(`SELECT ref,epoch FROM pending_deletes`)
	if err != nil {
		return fmt.Errorf("vfs: load pending deletes: %w", err)
	}
	for rows.Next() {
		var pd pendingDelete
		var ref string
		if err := rows.Scan(&ref, &pd.epoch); err != nil {
			rows.Close()
			return fmt.Errorf("vfs: load pending deletes: %w", err)
		}
		pd.ref = remote.Ref(ref)
		f.pendingDel = append(f.pendingDel, pd)
	}
	rows.Close()
	return nil
}

// --- refcount bookkeeping -------------------------------------------------------

// refEffects is the planned result of applying chunk refcount deltas. It is
// computed from memory, written in a transaction, and then applied to memory, so a
// failed transaction leaves memory untouched.
type refEffects struct {
	refs     map[crypt.ID]int64 // new refcount (>0)
	dead     []crypt.ID         // chunks whose refcount reaches 0
	packLive map[int64]int64    // new live bytes
	deadPack []int64            // packs whose live bytes reach 0
}

func (f *FS) planRefs(deltas map[crypt.ID]int64) *refEffects {
	e := &refEffects{refs: map[crypt.ID]int64{}, packLive: map[int64]int64{}}
	for id, d := range deltas {
		if d == 0 {
			continue
		}
		c := f.chunks[id]
		if c == nil {
			f.log.Error("vfs: refcount change for unknown chunk", "chunk", id)
			continue
		}
		n := c.refs + d
		if n > 0 {
			e.refs[id] = n
			continue
		}
		e.dead = append(e.dead, id)
		live, ok := e.packLive[c.pack]
		if !ok {
			if p := f.packs[c.pack]; p != nil {
				live = p.live
			}
		}
		e.packLive[c.pack] = live - c.len
	}
	for pid, live := range e.packLive {
		if live <= 0 {
			e.deadPack = append(e.deadPack, pid)
		}
	}
	return e
}

func (f *FS) execRefs(w *wtx, e *refEffects) {
	for id, n := range e.refs {
		w.do(f.st.updChunkRefs, n, id[:])
	}
	for _, id := range e.dead {
		w.do(f.st.delChunk, id[:])
	}
	for pid, live := range e.packLive {
		if live > 0 {
			w.do(f.st.updPackLive, live, pid)
		}
	}
	for _, pid := range e.deadPack {
		w.do(f.st.delPack, pid)
		if p := f.packs[pid]; p != nil {
			w.do(f.st.insPending, string(p.ref), f.snapEpoch)
		}
	}
}

func (f *FS) applyRefs(e *refEffects) {
	for id, n := range e.refs {
		f.chunks[id].refs = n
	}
	for _, id := range e.dead {
		delete(f.chunks, id)
		f.cache.remove(id)
	}
	for pid, live := range e.packLive {
		if p := f.packs[pid]; p != nil {
			p.live = live
		}
	}
	for _, pid := range e.deadPack {
		if p := f.packs[pid]; p != nil {
			f.pendingDel = append(f.pendingDel, pendingDelete{p.ref, f.snapEpoch})
			delete(f.packs, pid)
		}
	}
}

// --- inode persistence ----------------------------------------------------------

func (f *FS) writeAttrs(w *wtx, in *inode) {
	w.do(f.st.updAttrs, uint32(in.mode), in.size, in.mtime, in.ctime, in.atime, int64(in.ino))
}

// flushMetaLocked writes lazily-updated sizes/mtimes. Caller holds mu.
func (f *FS) flushMetaLocked() error {
	if len(f.metaDirty) == 0 {
		return nil
	}
	w := f.begin()
	f.flushMetaTx(w)
	if err := w.commit(); err != nil {
		f.log.Error("vfs: flush metadata", "err", err)
		return eio(err)
	}
	f.metaFlushed()
	return nil
}

// flushMetaTx adds the pending attribute writes to w; call metaFlushed after commit.
func (f *FS) flushMetaTx(w *wtx) {
	for in := range f.metaDirty {
		if !in.deleted {
			f.writeAttrs(w, in)
		}
	}
}

func (f *FS) metaFlushed() {
	if len(f.metaDirty) == 0 {
		return
	}
	for in := range f.metaDirty {
		in.metaDirty = false
	}
	clear(f.metaDirty)
	f.changeSeq++
}

func (f *FS) runMetaFlusher() {
	defer f.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-t.C:
			f.mu.Lock()
			f.flushMetaLocked()
			f.mu.Unlock()
		}
	}
}
