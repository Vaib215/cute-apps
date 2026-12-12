package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

const testPassword = "correct horse battery staple"

var (
	keyOnce    sync.Once
	testMaster []byte
	testKeys   *crypt.Keys
	testWrap   []byte
)

func keysForTest(t testing.TB) (*crypt.Keys, []byte) {
	keyOnce.Do(func() {
		var err error
		if testMaster, err = crypt.NewMasterKey(); err != nil {
			panic(err)
		}
		if testKeys, err = crypt.FromMaster(testMaster); err != nil {
			panic(err)
		}
		if testWrap, err = crypt.WrapMaster(testMaster, testPassword); err != nil {
			panic(err)
		}
	})
	return testKeys, testWrap
}

// testRemote wraps remote.Dir with counters and failure injection.
type testRemote struct {
	*remote.Dir
	puts, gets, dels atomic.Int64
	failPuts         atomic.Int64 // fail this many more Puts
	hangPuts         atomic.Bool  // block Puts until ctx is done
	failGets         atomic.Bool
}

func (r *testRemote) Put(ctx context.Context, name string, rd io.Reader, size int64) (remote.Ref, error) {
	r.puts.Add(1)
	if r.hangPuts.Load() {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if r.failPuts.Load() > 0 {
		r.failPuts.Add(-1)
		io.Copy(io.Discard, rd)
		return "", errors.New("injected put failure")
	}
	return r.Dir.Put(ctx, name, rd, size)
}

func (r *testRemote) Get(ctx context.Context, ref remote.Ref, off, n int64) ([]byte, error) {
	r.gets.Add(1)
	if r.failGets.Load() {
		return nil, errors.New("injected get failure")
	}
	return r.Dir.Get(ctx, ref, off, n)
}

func (r *testRemote) Delete(ctx context.Context, refs []remote.Ref) error {
	r.dels.Add(int64(len(refs)))
	return r.Dir.Delete(ctx, refs)
}

// blobs lists stored blob names (excluding the pin file).
func (r *testRemote) blobs(t testing.TB) []string {
	ents, err := os.ReadDir(r.Root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if n := e.Name(); n != "pinned" && !strings.HasSuffix(n, ".tmp") {
			out = append(out, n)
		}
	}
	return out
}

type env struct {
	t   testing.TB
	dir string
	rem *testRemote
	cfg Config
	fs  *FS
}

func newEnv(t testing.TB, mod func(*Config)) *env {
	t.Helper()
	dir := t.TempDir()
	d, err := remote.NewDir(filepath.Join(dir, "remote"))
	if err != nil {
		t.Fatal(err)
	}
	keys, wrap := keysForTest(t)
	e := &env{t: t, dir: dir, rem: &testRemote{Dir: d}}
	e.cfg = Config{
		DataDir:       filepath.Join(dir, "data"),
		CacheDir:      filepath.Join(dir, "cache"),
		CacheMax:      1 << 30,
		Keys:          keys,
		WrappedMaster: wrap,
		Remote:        e.rem,
		FlushIdle:     time.Hour,
		PackIdle:      time.Hour,
		SnapshotEvery: time.Hour,
		retryBase:     5 * time.Millisecond,
	}
	if mod != nil {
		mod(&e.cfg)
	}
	e.open()
	t.Cleanup(func() {
		if e.fs != nil {
			e.fs.Close()
		}
	})
	return e
}

func (e *env) open() {
	e.t.Helper()
	fs, err := Open(e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.fs = fs
}

func (e *env) close() {
	e.t.Helper()
	if err := e.fs.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.fs = nil
}

func (e *env) reopen() {
	e.t.Helper()
	e.close()
	e.open()
}

func (e *env) sync() {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := e.fs.SyncNow(ctx); err != nil {
		e.t.Fatal("SyncNow:", err)
	}
}

// resolve walks a slash path from the root.
func (e *env) resolve(p string) (fsapi.Attr, error) {
	a, err := e.fs.GetAttr(fsapi.RootIno)
	if err != nil {
		return a, err
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" {
			continue
		}
		if a, err = e.fs.Lookup(a.Ino, c); err != nil {
			return a, err
		}
	}
	return a, nil
}

func (e *env) mustCreate(parent fsapi.Ino, name string) fsapi.Ino {
	e.t.Helper()
	a, err := e.fs.Create(parent, name, 0o644)
	if err != nil {
		e.t.Fatal(err)
	}
	return a.Ino
}

func (e *env) mustWrite(ino fsapi.Ino, p []byte, off int64) {
	e.t.Helper()
	n, err := e.fs.WriteAt(ino, p, off)
	if err != nil || n != len(p) {
		e.t.Fatalf("WriteAt(%d, %d bytes, %d) = %d, %v", ino, len(p), off, n, err)
	}
}

func (e *env) readAll(ino fsapi.Ino) []byte {
	e.t.Helper()
	a, err := e.fs.GetAttr(ino)
	if err != nil {
		e.t.Fatal(err)
	}
	buf := make([]byte, a.Size)
	n, err := e.fs.ReadAt(ino, buf, 0)
	if err != nil && !(err == io.EOF && n == len(buf)) {
		e.t.Fatalf("ReadAt(%d): %d, %v", ino, n, err)
	}
	if n != len(buf) {
		e.t.Fatalf("ReadAt(%d): short %d/%d", ino, n, len(buf))
	}
	return buf
}

// treeEntry is a flattened description for comparisons.
type treeEntry struct {
	kind   string // d, f, l
	size   int64
	data   []byte
	target string
}

func (e *env) tree() map[string]treeEntry {
	e.t.Helper()
	out := map[string]treeEntry{}
	var walk func(ino fsapi.Ino, prefix string)
	walk = func(ino fsapi.Ino, prefix string) {
		ents, err := e.fs.ReadDir(ino)
		if err != nil {
			e.t.Fatal(err)
		}
		if !sort.SliceIsSorted(ents, func(i, j int) bool { return ents[i].Name < ents[j].Name }) {
			e.t.Fatal("ReadDir not sorted")
		}
		for _, d := range ents {
			p := prefix + d.Name
			switch {
			case d.Attr.IsDir():
				out[p] = treeEntry{kind: "d"}
				walk(d.Attr.Ino, p+"/")
			case d.Attr.Mode&os.ModeSymlink != 0:
				out[p] = treeEntry{kind: "l", target: d.Attr.Target}
			default:
				out[p] = treeEntry{kind: "f", size: d.Attr.Size, data: e.readAll(d.Attr.Ino)}
			}
		}
	}
	walk(fsapi.RootIno, "")
	return out
}

func realTree(t testing.TB, root string) map[string]treeEntry {
	t.Helper()
	out := map[string]treeEntry{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.IsDir():
			out[rel] = treeEntry{kind: "d"}
		case info.Mode()&os.ModeSymlink != 0:
			tg, _ := os.Readlink(p)
			out[rel] = treeEntry{kind: "l", target: tg}
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = treeEntry{kind: "f", size: info.Size(), data: b}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diffTrees(t testing.TB, want, got map[string]treeEntry) {
	t.Helper()
	var problems []string
	for p, w := range want {
		g, ok := got[p]
		switch {
		case !ok:
			problems = append(problems, "missing "+p)
		case g.kind != w.kind:
			problems = append(problems, p+": kind "+g.kind+" want "+w.kind)
		case g.target != w.target:
			problems = append(problems, p+": target "+g.target+" want "+w.target)
		case g.size != w.size:
			problems = append(problems, p+": size differs")
		case !bytes.Equal(g.data, w.data):
			off := 0
			for off < len(g.data) && g.data[off] == w.data[off] {
				off++
			}
			problems = append(problems, p+": content differs at "+itoa(off))
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			problems = append(problems, "unexpected "+p)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		if len(problems) > 20 {
			problems = problems[:20]
		}
		t.Fatalf("trees differ:\n%s", strings.Join(problems, "\n"))
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
