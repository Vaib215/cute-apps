package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// TestModel applies thousands of random operations to both the vfs and a real
// directory and compares the full trees regularly, interleaved with syncs, cache
// evictions and Close+reopen (with and without dirty data).
func TestModel(t *testing.T) {
	cases := []struct {
		name  string
		ops   int
		bs    int64
		quick bool // background uploader with tiny idle times
		cache int64
	}{
		{"small-blocks-explicit-sync", 3000, 16 << 10, false, 1 << 30},
		{"small-blocks-background-upload", 3000, 16 << 10, true, 40 << 10},
		{"4MiB-blocks", 250, DefaultBlockSize, true, 6 << 20},
	}
	if testing.Short() {
		cases = cases[:1]
		cases[0].ops = 500
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seed := uint64(time.Now().UnixNano())
			t.Logf("seed %d", seed)
			runModel(t, seed+uint64(i), c.ops, c.bs, c.quick, c.cache)
		})
	}
}

type modelRun struct {
	t    *testing.T
	r    *rand.Rand
	e    *env
	real string
	bs   int64
	op   int
}

func runModel(t *testing.T, seed uint64, ops int, bs int64, quick bool, cacheMax int64) {
	e := newEnv(t, func(c *Config) {
		c.blockSize = bs
		c.packTarget = 4 * bs
		c.CacheMax = cacheMax
		if quick {
			c.FlushIdle = 2 * time.Millisecond
			c.PackIdle = 5 * time.Millisecond
			c.SnapshotEvery = 50 * time.Millisecond
		}
	})
	m := &modelRun{t: t, r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), e: e, real: filepath.Join(t.TempDir(), "real"), bs: bs}
	if err := os.Mkdir(m.real, 0o755); err != nil {
		t.Fatal(err)
	}
	for m.op = 0; m.op < ops; m.op++ {
		m.step()
		if m.op%25 == 24 {
			m.compare("periodic")
		}
	}
	m.compare("final")
	e.sync()
	e.reopen()
	e.fs.cache.dropAll()
	m.compare("final after sync+reopen+evict")
	if st := e.fs.Status(); st.DirtyBlocks != 0 {
		t.Fatalf("dirty after final sync: %+v", st)
	}
	m.checkRefcounts()
	st := e.fs.Status()
	t.Logf("puts=%d gets=%d deletes=%d packs=%d cache=%d", e.rem.puts.Load(), e.rem.gets.Load(), e.rem.dels.Load(), st.Packs, st.CacheBytes)
}

func (m *modelRun) compare(what string) {
	m.t.Helper()
	got := m.e.tree()
	want := realTree(m.t, m.real)
	defer func() {
		if m.t.Failed() {
			m.t.Logf("at op %d (%s)", m.op, what)
		}
	}()
	diffTrees(m.t, want, got)
}

// checkRefcounts verifies chunk refcounts and pack live bytes match the blocks.
func (m *modelRun) checkRefcounts() {
	f := m.e.fs
	f.mu.Lock()
	defer f.mu.Unlock()
	refs := map[[32]byte]int64{}
	for _, in := range f.inodes {
		for _, b := range in.blocks {
			if b.hasChunk {
				refs[b.chunk]++
			}
		}
	}
	live := map[int64]int64{}
	for id, c := range f.chunks {
		if refs[id] != c.refs {
			m.t.Fatalf("chunk %s refcount %d, blocks say %d", id, c.refs, refs[id])
		}
		live[c.pack] += c.len
		if f.packs[c.pack] == nil {
			m.t.Fatalf("chunk %s in missing pack %d", id, c.pack)
		}
	}
	for id := range refs {
		if f.chunks[id] == nil {
			m.t.Fatalf("block references missing chunk %x", id)
		}
	}
	for pid, p := range f.packs {
		if live[pid] != p.live {
			m.t.Fatalf("pack %d live %d, chunks say %d", pid, p.live, live[pid])
		}
	}
}

// listPaths returns all real paths (relative), dirs and others separately.
func (m *modelRun) listPaths() (dirs, all []string) {
	dirs = []string{""}
	filepath.Walk(m.real, func(p string, info os.FileInfo, err error) error {
		if err != nil || p == m.real {
			return nil
		}
		rel, _ := filepath.Rel(m.real, p)
		all = append(all, rel)
		if info.IsDir() {
			dirs = append(dirs, rel)
		}
		return nil
	})
	sort.Strings(all)
	return dirs, all
}

func (m *modelRun) files() []string {
	_, all := m.listPaths()
	var out []string
	for _, p := range all {
		if info, err := os.Lstat(filepath.Join(m.real, p)); err == nil && info.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

func (m *modelRun) pick(s []string) string { return s[m.r.IntN(len(s))] }

var names = []string{"a", "b", "c", "d", "e", "f"}

func (m *modelRun) newPath() string {
	dirs, _ := m.listPaths()
	return path.Join(m.pick(dirs), m.pick(names))
}

// vparent resolves the parent directory of p in the vfs.
func (m *modelRun) vparent(p string) (fsapi.Ino, string, error) {
	dir, name := path.Split(p)
	a, err := m.e.resolve(strings.TrimSuffix(dir, "/"))
	return a.Ino, name, err
}

func (m *modelRun) agree(what string, realErr, vErr error) {
	m.t.Helper()
	if (realErr == nil) != (vErr == nil) {
		m.t.Fatalf("op %d %s: real err %v, vfs err %v", m.op, what, realErr, vErr)
	}
}

func (m *modelRun) offset() int64 {
	switch m.r.IntN(4) {
	case 0: // near a block boundary
		k := int64(m.r.IntN(4))
		return max(0, k*m.bs+int64(m.r.IntN(64))-32)
	case 1:
		return 0
	default:
		return int64(m.r.IntN(int(3*m.bs + m.bs/2)))
	}
}

func (m *modelRun) length() int {
	switch m.r.IntN(5) {
	case 0:
		return m.r.IntN(int(2*m.bs)) + 1 // spans blocks
	case 1:
		return int(m.bs) // exactly a block
	default:
		return m.r.IntN(4096) + 1
	}
}

var patterns = [][]byte{bytes.Repeat([]byte("dedup-me!"), 1<<20), make([]byte, 8<<20)}

func (m *modelRun) data(n int) []byte {
	switch m.r.IntN(4) {
	case 0:
		p := patterns[m.r.IntN(len(patterns))]
		return append([]byte(nil), p[:n]...)
	default:
		b := make([]byte, n)
		for i := 0; i < n; i += 8 {
			v := m.r.Uint64()
			for j := 0; j < 8 && i+j < n; j++ {
				b[i+j] = byte(v >> (8 * j))
			}
		}
		return b
	}
}

func (m *modelRun) step() {
	t := m.t
	e := m.e
	switch op := m.r.IntN(100); {
	case op < 10: // create
		p := m.newPath()
		fh, rerr := os.OpenFile(filepath.Join(m.real, p), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if rerr == nil {
			fh.Close()
		}
		parent, name, verr := m.vparent(p)
		if verr == nil {
			_, verr = e.fs.Create(parent, name, 0o644)
		}
		m.agree("create "+p, rerr, verr)
	case op < 15: // mkdir
		p := m.newPath()
		rerr := os.Mkdir(filepath.Join(m.real, p), 0o755)
		parent, name, verr := m.vparent(p)
		if verr == nil {
			_, verr = e.fs.Mkdir(parent, name, 0o755)
		}
		m.agree("mkdir "+p, rerr, verr)
	case op < 17: // symlink
		p := m.newPath()
		target := "t-" + m.pick(names)
		rerr := os.Symlink(target, filepath.Join(m.real, p))
		parent, name, verr := m.vparent(p)
		if verr == nil {
			_, verr = e.fs.Symlink(parent, name, target)
		}
		m.agree("symlink "+p, rerr, verr)
	case op < 50: // write
		files := m.files()
		if len(files) == 0 {
			return
		}
		p := m.pick(files)
		off, data := m.offset(), m.data(m.length())
		fh, err := os.OpenFile(filepath.Join(m.real, p), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fh.WriteAt(data, off); err != nil {
			t.Fatal(err)
		}
		fh.Close()
		a, err := e.resolve(p)
		if err != nil {
			t.Fatalf("op %d: resolve %s: %v", m.op, p, err)
		}
		if n, err := e.fs.WriteAt(a.Ino, data, off); err != nil || n != len(data) {
			t.Fatalf("op %d: write %s: %d %v", m.op, p, n, err)
		}
	case op < 60: // truncate
		files := m.files()
		if len(files) == 0 {
			return
		}
		p := m.pick(files)
		size := m.offset()
		if err := os.Truncate(filepath.Join(m.real, p), size); err != nil {
			t.Fatal(err)
		}
		a, _ := e.resolve(p)
		if _, err := e.fs.SetAttr(a.Ino, fsapi.SetAttr{Size: &size}); err != nil {
			t.Fatalf("op %d: truncate %s: %v", m.op, p, err)
		}
	case op < 72: // read a random range
		files := m.files()
		if len(files) == 0 {
			return
		}
		p := m.pick(files)
		off, n := m.offset(), m.length()
		want := make([]byte, n)
		fh, _ := os.Open(filepath.Join(m.real, p))
		wn, _ := fh.ReadAt(want, off)
		fh.Close()
		a, _ := e.resolve(p)
		got := make([]byte, n)
		gn, err := e.fs.ReadAt(a.Ino, got, off)
		if err != nil && err != io.EOF {
			t.Fatalf("op %d: read: %v", m.op, err)
		}
		if gn != wn || !bytes.Equal(got[:gn], want[:wn]) {
			t.Fatalf("op %d: read %s [%d+%d]: got %d bytes, want %d (equal=%v)", m.op, p, off, n, gn, wn, bytes.Equal(got[:gn], want[:wn]))
		}
		if (gn < n) != (err == io.EOF) {
			t.Fatalf("op %d: EOF semantics: n=%d len=%d err=%v", m.op, gn, n, err)
		}
	case op < 82: // rename
		_, all := m.listPaths()
		if len(all) == 0 {
			return
		}
		src := m.pick(all)
		dst := m.newPath()
		if m.r.IntN(3) == 0 {
			dst = m.pick(all) // onto an existing path
		}
		rerr := syscall.Rename(filepath.Join(m.real, src), filepath.Join(m.real, dst)) // rename(2); os.Rename refuses existing dirs
		sp, sn, verr := m.vparent(src)
		var dp fsapi.Ino
		var dn string
		if verr == nil {
			dp, dn, verr = m.vparent(dst)
		}
		if verr == nil {
			verr = e.fs.Rename(sp, sn, dp, dn)
		}
		m.agree(fmt.Sprintf("rename %s -> %s", src, dst), rerr, verr)
		if rerr != nil && verr != nil && errors.Is(rerr, os.ErrNotExist) != errors.Is(verr, os.ErrNotExist) {
			t.Fatalf("op %d: rename errors differ: %v vs %v", m.op, rerr, verr)
		}
	case op < 90: // remove
		_, all := m.listPaths()
		if len(all) == 0 {
			return
		}
		p := m.pick(all)
		rerr := os.Remove(filepath.Join(m.real, p))
		parent, name, verr := m.vparent(p)
		if verr == nil {
			verr = e.fs.Remove(parent, name)
		}
		m.agree("remove "+p, rerr, verr)
	case op < 94:
		e.sync()
	case op < 96:
		e.fs.cache.dropAll()
	case op < 98:
		e.reopen() // possibly with dirty data
	default:
		// Fsync + a short-deadline sync that may be interrupted mid-upload.
		if files := m.files(); len(files) > 0 {
			a, _ := e.resolve(m.pick(files))
			if err := e.fs.Fsync(a.Ino); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(m.r.IntN(3))*time.Millisecond)
		e.fs.SyncNow(ctx)
		cancel()
	}
}
