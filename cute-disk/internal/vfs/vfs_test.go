package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func TestNamespace(t *testing.T) {
	e := newEnv(t, nil)
	fs := e.fs
	root, err := fs.GetAttr(fsapi.RootIno)
	if err != nil || !root.IsDir() || root.Nlink != 2 {
		t.Fatalf("root = %+v, %v", root, err)
	}
	d, err := fs.Mkdir(fsapi.RootIno, "docs", 0o755)
	if err != nil || !d.IsDir() || d.Mode.Perm() != 0o755 {
		t.Fatalf("mkdir = %+v, %v", d, err)
	}
	f := e.mustCreate(d.Ino, "a.txt")
	if _, err := fs.Symlink(d.Ino, "link", "a.txt"); err != nil {
		t.Fatal(err)
	}
	e.mustCreate(fsapi.RootIno, "z")
	e.mustCreate(fsapi.RootIno, "b")

	ents, err := fs.ReadDir(fsapi.RootIno)
	if err != nil || len(ents) != 3 || ents[0].Name != "b" || ents[1].Name != "docs" || ents[2].Name != "z" {
		t.Fatalf("readdir = %+v, %v", ents, err)
	}
	if r, _ := fs.GetAttr(fsapi.RootIno); r.Nlink != 3 {
		t.Fatalf("root nlink = %d, want 3", r.Nlink)
	}
	l, err := fs.Lookup(d.Ino, "link")
	if err != nil || l.Mode&os.ModeSymlink == 0 || l.Target != "a.txt" || l.Size != 5 {
		t.Fatalf("lookup link = %+v, %v", l, err)
	}
	if a, err := fs.Lookup(d.Ino, ".."); err != nil || a.Ino != fsapi.RootIno {
		t.Fatalf("lookup .. = %+v, %v", a, err)
	}
	p, err := fs.Path(f)
	if err != nil || len(p) != 2 || p[0] != "docs" || p[1] != "a.txt" {
		t.Fatalf("path = %v, %v", p, err)
	}
	if p, err := fs.Path(fsapi.RootIno); err != nil || len(p) != 0 {
		t.Fatalf("root path = %v, %v", p, err)
	}

	// SetAttr mode and times.
	mode := os.FileMode(0o600)
	mt := time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC)
	a, err := fs.SetAttr(f, fsapi.SetAttr{Mode: &mode, Mtime: &mt, Atime: &mt})
	if err != nil || a.Mode != 0o600 || !a.Mtime.Equal(mt) || !a.Atime.Equal(mt) {
		t.Fatalf("setattr = %+v, %v", a, err)
	}

	// Everything survives a reopen; inode numbers are not reused.
	e.reopen()
	a2, err := e.fs.GetAttr(f)
	if err != nil || a2.Mode != 0o600 || !a2.Mtime.Equal(mt) {
		t.Fatalf("after reopen = %+v, %v", a2, err)
	}
	last := e.mustCreate(fsapi.RootIno, "last")
	if err := e.fs.Remove(fsapi.RootIno, "last"); err != nil {
		t.Fatal(err)
	}
	e.reopen()
	if n := e.mustCreate(fsapi.RootIno, "new"); n <= last {
		t.Fatalf("inode %d reused (highest before %d)", n, last)
	}
	st, err := e.fs.StatFS()
	if err != nil || st.TotalBytes != virtualCapacity || st.FreeFiles >= st.TotalFiles {
		t.Fatalf("statfs = %+v, %v", st, err)
	}
}

func TestErrnos(t *testing.T) {
	e := newEnv(t, nil)
	fs := e.fs
	is := func(err, target error, what string) {
		t.Helper()
		if !errors.Is(err, target) {
			t.Fatalf("%s: got %v, want %v", what, err, target)
		}
	}
	file := e.mustCreate(fsapi.RootIno, "file")
	dir, _ := fs.Mkdir(fsapi.RootIno, "dir", 0o755)
	e.mustCreate(dir.Ino, "inner")
	empty, _ := fs.Mkdir(fsapi.RootIno, "empty", 0o755)
	sub, _ := fs.Mkdir(dir.Ino, "sub", 0o755)

	_, err := fs.Create(fsapi.RootIno, "file", 0o644)
	is(err, os.ErrExist, "create existing")
	_, err = fs.Mkdir(fsapi.RootIno, "dir", 0o755)
	is(err, os.ErrExist, "mkdir existing")
	_, err = fs.Create(file, "x", 0o644)
	is(err, syscall.ENOTDIR, "create in file")
	_, err = fs.Lookup(file, "x")
	is(err, syscall.ENOTDIR, "lookup in file")
	_, err = fs.ReadDir(file)
	is(err, syscall.ENOTDIR, "readdir file")
	_, err = fs.Lookup(fsapi.RootIno, "nope")
	is(err, os.ErrNotExist, "lookup missing")
	_, err = fs.GetAttr(9999)
	is(err, os.ErrNotExist, "getattr missing")
	is(fs.Remove(fsapi.RootIno, "nope"), os.ErrNotExist, "remove missing")
	err = fs.Remove(fsapi.RootIno, "dir")
	is(err, syscall.ENOTEMPTY, "remove non-empty")
	if errors.Is(err, os.ErrExist) {
		t.Fatal("ENOTEMPTY must not look like ErrExist")
	}
	_, err = fs.ReadAt(dir.Ino, make([]byte, 4), 0)
	is(err, syscall.EISDIR, "read dir")
	_, err = fs.WriteAt(dir.Ino, []byte("x"), 0)
	is(err, syscall.EISDIR, "write dir")
	sz := int64(0)
	_, err = fs.SetAttr(dir.Ino, fsapi.SetAttr{Size: &sz})
	is(err, syscall.EISDIR, "truncate dir")
	neg := int64(-1)
	_, err = fs.SetAttr(file, fsapi.SetAttr{Size: &neg})
	is(err, os.ErrInvalid, "negative truncate")
	_, err = fs.WriteAt(file, []byte("x"), -1)
	is(err, os.ErrInvalid, "negative offset")
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00b", string(bytes.Repeat([]byte("n"), 256))} {
		_, err = fs.Create(fsapi.RootIno, bad, 0o644)
		is(err, os.ErrInvalid, "bad name "+bad)
	}

	// Rename errors.
	is(fs.Rename(fsapi.RootIno, "dir", fsapi.RootIno, "file"), syscall.ENOTDIR, "rename dir over file")
	is(fs.Rename(fsapi.RootIno, "file", fsapi.RootIno, "dir"), syscall.EISDIR, "rename file over dir")
	is(fs.Rename(fsapi.RootIno, "empty", fsapi.RootIno, "dir"), syscall.ENOTEMPTY, "rename over non-empty dir")
	err = fs.Rename(fsapi.RootIno, "dir", sub.Ino, "x")
	is(err, syscall.EINVAL, "rename into own subtree")
	is(err, os.ErrInvalid, "rename into own subtree (os.ErrInvalid)")
	is(fs.Rename(fsapi.RootIno, "dir", dir.Ino, "x"), syscall.EINVAL, "rename into self")
	is(fs.Rename(fsapi.RootIno, "nope", fsapi.RootIno, "x"), os.ErrNotExist, "rename missing")
	is(fs.Rename(fsapi.RootIno, "file", file, "x"), syscall.ENOTDIR, "rename into file")

	// Rename over an existing file replaces it (and drops its data).
	other := e.mustCreate(fsapi.RootIno, "other")
	e.mustWrite(other, []byte("other data"), 0)
	e.mustWrite(file, []byte("file data"), 0)
	if err := fs.Rename(fsapi.RootIno, "file", fsapi.RootIno, "other"); err != nil {
		t.Fatal(err)
	}
	a, err := fs.Lookup(fsapi.RootIno, "other")
	if err != nil || a.Ino != file {
		t.Fatalf("after rename: %+v %v", a, err)
	}
	_, err = fs.GetAttr(other)
	is(err, os.ErrNotExist, "replaced inode")
	_, err = fs.ReadAt(other, make([]byte, 1), 0)
	is(err, os.ErrNotExist, "read replaced inode")
	if got := e.readAll(file); string(got) != "file data" {
		t.Fatalf("content %q", got)
	}
	// Rename dir over empty dir, then rename to itself.
	if err := fs.Rename(fsapi.RootIno, "dir", fsapi.RootIno, "empty"); err != nil {
		t.Fatal(err)
	}
	_, err = fs.GetAttr(empty.Ino)
	is(err, os.ErrNotExist, "replaced empty dir")
	if p, _ := fs.Path(sub.Ino); len(p) != 2 || p[0] != "empty" {
		t.Fatalf("path after dir rename: %v", p)
	}
	if err := fs.Rename(fsapi.RootIno, "other", fsapi.RootIno, "other"); err != nil {
		t.Fatal(err)
	}
	// Remove of an empty dir works; removing the root's parent "." is invalid.
	if err := fs.Remove(dir.Ino, "sub"); err != nil {
		t.Fatal(err)
	}
	is(fs.Remove(fsapi.RootIno, "."), os.ErrInvalid, "remove .")
	if e.fs.Close() != nil {
		t.Fatal("close")
	}
	_, err = e.fs.GetAttr(fsapi.RootIno)
	is(err, os.ErrClosed, "after close")
	e.fs = nil
}

func TestReadWrite(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 4096 })
	r := rand.New(rand.NewPCG(1, 2))
	ino := e.mustCreate(fsapi.RootIno, "f")
	model := []byte{}
	write := func(off int, n int) {
		p := randBytes(r, n)
		e.mustWrite(ino, p, int64(off))
		if off+n > len(model) {
			model = append(model, make([]byte, off+n-len(model))...)
		}
		copy(model[off:], p)
	}
	check := func(what string) {
		t.Helper()
		if got := e.readAll(ino); !bytes.Equal(got, model) {
			t.Fatalf("%s: content mismatch (len %d vs %d)", what, len(got), len(model))
		}
	}
	write(0, 10)
	write(4090, 20)    // across a boundary
	write(20000, 5000) // sparse gap, multi-block
	check("initial")

	// ReadAt EOF semantics.
	buf := make([]byte, 100)
	n, err := e.fs.ReadAt(ino, buf, int64(len(model))-10)
	if n != 10 || err != io.EOF {
		t.Fatalf("read at end: %d %v", n, err)
	}
	n, err = e.fs.ReadAt(ino, buf, int64(len(model))+5)
	if n != 0 || err != io.EOF {
		t.Fatalf("read past end: %d %v", n, err)
	}
	n, err = e.fs.ReadAt(ino, buf, 0)
	if n != 100 || err != nil {
		t.Fatalf("read inside: %d %v", n, err)
	}

	e.sync()
	check("after sync")
	e.fs.cache.dropAll()
	check("after cache drop")

	// Truncate inside a clean block, extend, write past old end.
	trunc := func(sz int) {
		s := int64(sz)
		if _, err := e.fs.SetAttr(ino, fsapi.SetAttr{Size: &s}); err != nil {
			t.Fatal(err)
		}
		if sz < len(model) {
			model = model[:sz]
		} else {
			model = append(model, make([]byte, sz-len(model))...)
		}
	}
	trunc(22222)
	check("truncate down")
	trunc(30000)
	check("extend")
	write(22300, 10)
	check("write after extend")
	e.sync()
	e.fs.cache.dropAll()
	check("after second sync")
	trunc(0)
	check("truncate to zero")
	write(5, 5)
	e.reopen()
	check("after reopen with dirty data")
	if st := e.fs.Status(); st.DirtyBlocks != 1 {
		t.Fatalf("dirty blocks after reopen = %d", st.DirtyBlocks)
	}
	e.sync()
	if st := e.fs.Status(); st.DirtyBlocks != 0 || st.DirtyBytes != 0 || st.LastUpload.IsZero() || st.LastSnapshot.IsZero() {
		t.Fatalf("status after sync = %+v", st)
	}
	if err := e.fs.Fsync(ino); err != nil {
		t.Fatal(err)
	}
}

// TestOverlay checks that writing into a clean block whose chunk is not cached
// never touches the network, and that the base is merged correctly.
func TestOverlay(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 64 << 10 })
	r := rand.New(rand.NewPCG(3, 4))
	ino := e.mustCreate(fsapi.RootIno, "f")
	model := randBytes(r, 200<<10)
	e.mustWrite(ino, model, 0)
	e.sync()
	e.fs.cache.dropAll()
	e.rem.failGets.Store(true) // any Get now fails

	p := randBytes(r, 1000)
	e.mustWrite(ino, p, 70000) // inside block 1
	copy(model[70000:], p)
	s := int64(150000) // truncate inside block 2 (clean, uncached)
	if _, err := e.fs.SetAttr(ino, fsapi.SetAttr{Size: &s}); err != nil {
		t.Fatal(err)
	}
	model = model[:s]
	e.mustWrite(ino, []byte("tail"), 160000) // past the truncation: gap must be zeros
	model = append(model, make([]byte, 10000)...)
	model = append(model, "tail"...)
	// Wait for the (failing) prefetches to finish so they cannot race the flag.
	time.Sleep(50 * time.Millisecond)
	e.rem.failGets.Store(false)
	if got := e.readAll(ino); !bytes.Equal(got, model) {
		t.Fatal("overlay read mismatch")
	}
	e.reopen() // overlay state must survive a restart
	if got := e.readAll(ino); !bytes.Equal(got, model) {
		t.Fatal("overlay read mismatch after reopen")
	}
	e.sync()
	e.fs.cache.dropAll()
	if got := e.readAll(ino); !bytes.Equal(got, model) {
		t.Fatal("merged content mismatch")
	}
}

func TestCrashDuringUpload(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 64 << 10 })
	r := rand.New(rand.NewPCG(5, 6))
	ino := e.mustCreate(fsapi.RootIno, "f")
	data := randBytes(r, 300<<10)
	e.mustWrite(ino, data, 0)

	// 1. Put hangs: SyncNow times out, Close must not hang, data stays.
	e.rem.hangPuts.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	if err := e.fs.SyncNow(ctx); err == nil {
		t.Fatal("SyncNow succeeded with a hanging remote")
	}
	cancel()
	if st := e.fs.Status(); st.DirtyBlocks == 0 {
		t.Fatal("blocks became clean without an upload")
	}
	done := make(chan struct{})
	go func() { e.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung")
	}
	e.rem.hangPuts.Store(false)

	// 2. Put fails a few times: retried, error surfaced, then succeeds.
	e.rem.failPuts.Store(3)
	e.open()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("data lost across close")
	}
	e.sync()
	if e.rem.failPuts.Load() != 0 {
		t.Fatal("failures were not retried")
	}
	e.fs.cache.dropAll()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("data lost after retried upload")
	}
	if st := e.fs.Status(); st.LastError != "" || st.DirtyBlocks != 0 {
		t.Fatalf("status %+v", st)
	}

	// 3. Error is visible while failing.
	e.mustWrite(ino, []byte("more"), 10)
	copy(data[10:], "more")
	e.rem.failPuts.Store(1 << 30)
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	e.fs.SyncNow(ctx)
	cancel()
	if st := e.fs.Status(); st.LastError == "" {
		t.Fatal("LastError not set")
	}
	e.close()
	e.rem.failPuts.Store(0)
	e.open()
	e.sync()
	e.fs.cache.dropAll()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("data lost after failing uploads")
	}
}

func TestRestore(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 64 << 10; c.packTarget = 256 << 10 })
	r := rand.New(rand.NewPCG(7, 8))
	d, _ := e.fs.Mkdir(fsapi.RootIno, "photos", 0o750)
	for i := range 5 {
		ino := e.mustCreate(d.Ino, "p"+itoa(i))
		e.mustWrite(ino, randBytes(r, r.IntN(400<<10)), 0)
	}
	e.fs.Symlink(fsapi.RootIno, "ln", "photos/p1")
	e.sync()
	// A second round of changes, so the first snapshot gets replaced.
	big := e.mustCreate(fsapi.RootIno, "big")
	e.mustWrite(big, randBytes(r, 1<<20), 0)
	e.fs.Remove(d.Ino, "p0")
	e.sync()
	want := e.tree()
	e.close()

	if _, err := Restore(context.Background(), e.rem, testPassword, e.cfg.DataDir); err == nil {
		t.Fatal("Restore over an existing index should fail")
	}
	os.RemoveAll(e.cfg.DataDir)
	os.RemoveAll(e.cfg.CacheDir)
	if _, err := Restore(context.Background(), e.rem, "wrong", e.cfg.DataDir); err == nil {
		t.Fatal("wrong password accepted")
	}
	master, err := Restore(context.Background(), e.rem, testPassword, e.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(master, testMaster) {
		t.Fatal("wrong master key")
	}
	e.open()
	diffTrees(t, want, e.tree())
	// The restored disk keeps working and replaces the old snapshot.
	before := len(e.rem.blobs(t))
	ino := e.mustCreate(fsapi.RootIno, "after-restore")
	e.mustWrite(ino, []byte("hello"), 0)
	e.sync()
	if after := len(e.rem.blobs(t)); after != before+1 { // +1 pack; old snapshot+pointer replaced
		t.Fatalf("blobs %d -> %d", before, after)
	}
}

func TestDedupAndGC(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 64 << 10 })
	r := rand.New(rand.NewPCG(9, 10))
	content := randBytes(r, 256<<10) // 4 blocks
	a := e.mustCreate(fsapi.RootIno, "a")
	b := e.mustCreate(fsapi.RootIno, "b")
	e.mustWrite(a, content, 0)
	e.mustWrite(b, content, 0)
	e.sync()
	f := e.fs
	f.mu.Lock()
	nChunks, nPacks := len(f.chunks), len(f.packs)
	var refs int64
	for _, c := range f.chunks {
		refs += c.refs
	}
	f.mu.Unlock()
	if nChunks != 4 || nPacks != 1 || refs != 8 {
		t.Fatalf("chunks=%d packs=%d refs=%d, want 4/1/8", nChunks, nPacks, refs)
	}
	// Same content again in a later pack: pure dedup, no new pack.
	c := e.mustCreate(fsapi.RootIno, "c")
	e.mustWrite(c, content[:128<<10], 0)
	e.sync()
	if st := e.fs.Status(); st.Packs != 1 {
		t.Fatalf("packs = %d after dedup write", st.Packs)
	}

	// Pack 2: other data. Then delete everything referencing pack 1 except one block.
	other := e.mustCreate(fsapi.RootIno, "other")
	e.mustWrite(other, randBytes(r, 128<<10), 0)
	e.sync()
	f.mu.Lock()
	var firstRef string
	for _, p := range f.packs {
		if p.id == 1 {
			firstRef = string(p.ref)
		}
	}
	f.mu.Unlock()
	e.fs.Remove(fsapi.RootIno, "a")
	e.fs.Remove(fsapi.RootIno, "c")
	s := int64(64 << 10)
	e.fs.SetAttr(b, fsapi.SetAttr{Size: &s}) // b keeps only its first block
	e.sync()
	f.mu.Lock()
	p1 := f.packs[1]
	f.mu.Unlock()
	if p1 == nil || p1.live*2 >= p1.size {
		t.Fatalf("pack 1 should be mostly dead: %+v", p1)
	}
	if err := e.fs.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, n := range e.rem.blobs(t) {
		if n == firstRef {
			t.Fatal("old pack not deleted after GC + snapshot")
		}
	}
	e.fs.cache.dropAll()
	if got := e.readAll(b); !bytes.Equal(got, content[:64<<10]) {
		t.Fatal("content lost by GC")
	}
	// Everything gone: all packs deleted after the next snapshot.
	e.fs.Remove(fsapi.RootIno, "b")
	e.fs.Remove(fsapi.RootIno, "other")
	e.sync()
	e.sync() // nothing changed: no new snapshot
	if st := e.fs.Status(); st.Packs != 0 {
		t.Fatalf("packs = %d", st.Packs)
	}
	if n := len(e.rem.blobs(t)); n != 2 { // snapshot + pointer
		t.Fatalf("remote has %d blobs, want 2: %v", n, e.rem.blobs(t))
	}
}

func TestPackTargetAndIdle(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.blockSize = 16 << 10
		c.packTarget = 64 << 10
		c.FlushIdle = 10 * time.Millisecond
		c.PackIdle = 30 * time.Millisecond
	})
	r := rand.New(rand.NewPCG(11, 12))
	ino := e.mustCreate(fsapi.RootIno, "f")
	data := randBytes(r, 200<<10)
	e.mustWrite(ino, data, 0)
	deadline := time.Now().Add(10 * time.Second)
	for e.fs.Status().DirtyBlocks > 0 {
		if time.Now().After(deadline) {
			t.Fatal("background uploader did not flush")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := e.fs.Status(); st.Packs < 3 {
		t.Fatalf("packs = %d, want >= 3 (target 64 KiB, 200 KiB data)", st.Packs)
	}
	e.fs.cache.dropAll()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("mismatch")
	}
}

func TestReadAheadAndCacheBound(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 16 << 10; c.CacheMax = 64 << 10 })
	r := rand.New(rand.NewPCG(13, 14))
	ino := e.mustCreate(fsapi.RootIno, "f")
	data := randBytes(r, 160<<10) // 10 blocks
	e.mustWrite(ino, data, 0)
	e.sync()
	if cb := e.fs.Status().CacheBytes; cb > 64<<10 {
		t.Fatalf("cache %d over bound", cb)
	}
	e.fs.cache.dropAll()
	buf := make([]byte, 16<<10)
	if _, err := e.fs.ReadAt(ino, buf, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f := e.fs
		f.mu.Lock()
		b := ino
		blk := f.inodes[b].blocks[3]
		f.mu.Unlock()
		if f.cache.has(blk.chunk) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("read-ahead did not fetch block 3")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The whole file still reads correctly through a too-small cache.
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("mismatch")
	}
	// Cache index survives reopen.
	e.reopen()
	if e.fs.Status().CacheBytes == 0 {
		t.Fatal("cache not rebuilt on open")
	}
}

func TestConcurrent(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.blockSize = 16 << 10
		c.packTarget = 128 << 10
		c.FlushIdle = time.Millisecond
		c.PackIdle = 5 * time.Millisecond
		c.CacheMax = 96 << 10
	})
	const workers = 6
	models := make([][]byte, workers)
	inos := make([]fsapi.Ino, workers)
	for i := range workers {
		inos[i] = e.mustCreate(fsapi.RootIno, "f"+itoa(i))
	}
	stop := make(chan struct{})
	errc := make(chan error, workers*3)
	done := make(chan struct{})
	go func() { // background chaos: syncs, cache drops, GC
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			e.fs.SyncNow(ctx)
			e.fs.GC(ctx)
			cancel()
			e.fs.cache.dropAll()
			e.fs.Status()
		}
	}()
	var wg = make(chan struct{}, workers*2)
	for i := range workers {
		go func() {
			defer func() { wg <- struct{}{} }()
			r := rand.New(rand.NewPCG(uint64(i), 99))
			model := []byte{}
			for range 300 {
				switch r.IntN(10) {
				case 0:
					sz := r.IntN(80 << 10)
					s := int64(sz)
					if _, err := e.fs.SetAttr(inos[i], fsapi.SetAttr{Size: &s}); err != nil {
						errc <- err
						return
					}
					if sz < len(model) {
						model = model[:sz]
					} else {
						model = append(model, make([]byte, sz-len(model))...)
					}
				case 1, 2, 3:
					buf := make([]byte, r.IntN(20<<10)+1)
					off := r.IntN(80 << 10)
					n, err := e.fs.ReadAt(inos[i], buf, int64(off))
					if err != nil && err != io.EOF {
						errc <- err
						return
					}
					want := []byte{}
					if off < len(model) {
						want = model[off:min(len(model), off+len(buf))]
					}
					if !bytes.Equal(buf[:n], want) {
						errc <- errors.New("concurrent read mismatch")
						return
					}
				default:
					off := r.IntN(80 << 10)
					p := randBytes(r, r.IntN(20<<10)+1)
					if _, err := e.fs.WriteAt(inos[i], p, int64(off)); err != nil {
						errc <- err
						return
					}
					if off+len(p) > len(model) {
						model = append(model, make([]byte, off+len(p)-len(model))...)
					}
					copy(model[off:], p)
				}
			}
			models[i] = model
		}()
		// A reader hammering another worker's file (content unchecked).
		go func() {
			defer func() { wg <- struct{}{} }()
			buf := make([]byte, 8<<10)
			for k := range 300 {
				e.fs.ReadAt(inos[(i+1)%workers], buf, int64(k*1000%(64<<10)))
				e.fs.GetAttr(inos[i])
				e.fs.ReadDir(fsapi.RootIno)
			}
		}()
	}
	for range workers * 2 {
		<-wg
	}
	close(stop)
	<-done
	select {
	case err := <-errc:
		t.Fatal(err)
	default:
	}
	check := func(what string) {
		for i := range workers {
			if got := e.readAll(inos[i]); !bytes.Equal(got, models[i]) {
				t.Fatalf("%s: file %d mismatch", what, i)
			}
		}
	}
	check("end")
	e.sync()
	e.reopen()
	e.fs.cache.dropAll()
	check("after reopen")
}

// TestHardCrash simulates kill -9: it snapshots DataDir (index, WAL and staging)
// at an instant with lazily-unflushed sizes and an overlay block in progress, then
// opens a fresh FS on the copy.
func TestHardCrash(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 16 << 10 })
	r := rand.New(rand.NewPCG(15, 16))
	a := e.mustCreate(fsapi.RootIno, "a")
	b := e.mustCreate(fsapi.RootIno, "b")
	da := randBytes(r, 50<<10)
	e.mustWrite(a, da, 0)
	e.sync()
	e.fs.cache.dropAll()
	// Overlay write into a clean block, a sparse extension, and a new file.
	p := randBytes(r, 3000)
	e.mustWrite(a, p, 20000)
	copy(da[20000:], p)
	tail := randBytes(r, 100)
	e.mustWrite(a, tail, 90000)
	da = append(da, make([]byte, 90000-len(da))...)
	da = append(da, tail...)
	db := randBytes(r, 40<<10)
	e.mustWrite(b, db, 0)

	crashDir := filepath.Join(e.dir, "crash")
	e.fs.mu.Lock() // a consistent instant: no index writes in flight
	if e.fs.inodes[a].metaDirty == false {
		e.fs.mu.Unlock()
		t.Fatal("expected unflushed size (test precondition)")
	}
	err := os.CopyFS(crashDir, os.DirFS(e.cfg.DataDir))
	e.fs.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	e.close()

	e.cfg.DataDir = crashDir
	e.open()
	if got := e.readAll(a); !bytes.Equal(got, da) {
		t.Fatal("file a differs after crash")
	}
	if got := e.readAll(b); !bytes.Equal(got, db) {
		t.Fatal("file b differs after crash")
	}
	e.sync()
	e.fs.cache.dropAll()
	if got := e.readAll(a); !bytes.Equal(got, da) {
		t.Fatal("file a differs after crash + sync")
	}
}

func BenchmarkSequentialWrite(b *testing.B) {
	e := newEnv(b, nil)
	ino := e.mustCreate(fsapi.RootIno, "f")
	buf := randBytes(rand.New(rand.NewPCG(1, 1)), 1<<20)
	b.SetBytes(int64(len(buf)))
	b.ResetTimer()
	for i := range b.N {
		if _, err := e.fs.WriteAt(ino, buf, int64(i)*int64(len(buf))); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSequentialWrite32K(b *testing.B) {
	e := newEnv(b, nil)
	ino := e.mustCreate(fsapi.RootIno, "f")
	buf := randBytes(rand.New(rand.NewPCG(1, 1)), 32<<10)
	b.SetBytes(int64(len(buf)))
	b.ResetTimer()
	for i := range b.N {
		if _, err := e.fs.WriteAt(ino, buf, int64(i)*int64(len(buf))); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCachedRead(b *testing.B) {
	e := newEnv(b, nil)
	ino := e.mustCreate(fsapi.RootIno, "f")
	const size = 64 << 20
	e.mustWrite(ino, randBytes(rand.New(rand.NewPCG(1, 1)), size), 0)
	e.sync() // clean blocks, served from the read cache
	buf := make([]byte, 1<<20)
	b.SetBytes(int64(len(buf)))
	b.ResetTimer()
	for i := range b.N {
		if _, err := e.fs.ReadAt(ino, buf, int64(i%(size/len(buf)))*int64(len(buf))); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCreateFile(b *testing.B) {
	e := newEnv(b, nil)
	b.ResetTimer()
	for i := range b.N {
		e.mustCreate(fsapi.RootIno, "f"+itoa(i))
	}
}

// TestFullOverwriteNoDownload: rewriting whole uncached blocks uploads without
// fetching the old chunks.
func TestFullOverwriteNoDownload(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.blockSize = 16 << 10 })
	r := rand.New(rand.NewPCG(17, 18))
	ino := e.mustCreate(fsapi.RootIno, "f")
	e.mustWrite(ino, randBytes(r, 64<<10), 0)
	e.sync()
	e.fs.cache.dropAll()
	e.rem.failGets.Store(true)
	data := randBytes(r, 64<<10)
	for off := 0; off < len(data); off += 4096 { // in small pieces
		e.mustWrite(ino, data[off:off+4096], int64(off))
	}
	time.Sleep(20 * time.Millisecond) // let failing base prefetches finish
	gets := e.rem.gets.Load()
	e.sync()
	if g := e.rem.gets.Load(); g != gets {
		t.Fatalf("sync fetched %d chunks for fully overwritten blocks", g-gets)
	}
	e.rem.failGets.Store(false)
	e.fs.cache.dropAll()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("mismatch")
	}
}
