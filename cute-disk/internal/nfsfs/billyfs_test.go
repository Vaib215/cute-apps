package nfsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	nfs "github.com/willscott/go-nfs"
	"github.com/willscott/go-nfs/file"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
	"github.com/Vaib215/cute-apps/cute-disk/internal/nfsfs/memback"
)

func newTestFS(t *testing.T) (*FS, *memback.Backend) {
	t.Helper()
	b := memback.New()
	return NewFS(b), b
}

func writeFile(t *testing.T, f *FS, name string, data []byte) {
	t.Helper()
	fh, err := f.Create(name)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if _, err := fh.Write(data); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, f *FS, name string) []byte {
	t.Helper()
	fh, err := f.Open(name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer fh.Close()
	b, err := io.ReadAll(fh)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return b
}

func TestReadWriteSeekTruncate(t *testing.T) {
	f, _ := newTestFS(t)
	writeFile(t, f, "a.txt", []byte("hello world"))
	if got := readFile(t, f, "a.txt"); string(got) != "hello world" {
		t.Fatalf("got %q", got)
	}

	// go-nfs WRITE: OpenFile(O_RDWR) + Seek + Write.
	fh, err := f.OpenFile("a.txt", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.Seek(6, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.Write([]byte("WORLD!!")); err != nil {
		t.Fatal(err)
	}
	if end, _ := fh.Seek(0, io.SeekEnd); end != 13 {
		t.Fatalf("end = %d", end)
	}
	buf := make([]byte, 20)
	n, err := fh.ReadAt(buf, 0)
	if err != io.EOF || string(buf[:n]) != "hello WORLD!!" {
		t.Fatalf("ReadAt = %q, %v", buf[:n], err)
	}
	if err := fh.Truncate(5); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if got := readFile(t, f, "a.txt"); string(got) != "hello" {
		t.Fatalf("after truncate %q", got)
	}

	// Writes past EOF leave a zero gap.
	fh, _ = f.OpenFile("a.txt", os.O_WRONLY, 0)
	fh.Seek(8, io.SeekStart)
	fh.Write([]byte("x"))
	fh.Close()
	if got := readFile(t, f, "a.txt"); !bytes.Equal(got, []byte("hello\x00\x00\x00x")) {
		t.Fatalf("sparse write %q", got)
	}

	// O_APPEND.
	fh, _ = f.OpenFile("a.txt", os.O_WRONLY|os.O_APPEND, 0)
	fh.Write([]byte("!"))
	fh.Close()
	if got := readFile(t, f, "a.txt"); string(got[len(got)-2:]) != "x!" {
		t.Fatalf("append %q", got)
	}

	// Create truncates.
	writeFile(t, f, "a.txt", []byte("new"))
	if got := readFile(t, f, "a.txt"); string(got) != "new" {
		t.Fatalf("recreate %q", got)
	}
}

// The fcopyfile bug: go-nfs implements SETATTR(size) — i.e. ftruncate(), which
// copyfile's DATA path always calls at the end — as OpenFile(O_WRONLY|O_EXCL)
// on an existing file.
func TestExclWithoutCreateOpensExisting(t *testing.T) {
	f, _ := newTestFS(t)
	writeFile(t, f, "x", []byte("12345"))
	fh, err := f.OpenFile("x", os.O_WRONLY|os.O_EXCL, 0)
	if err != nil {
		t.Fatalf("O_WRONLY|O_EXCL on existing file: %v", err)
	}
	if err := fh.Truncate(2); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if got := readFile(t, f, "x"); string(got) != "12" {
		t.Fatalf("got %q", got)
	}
	if _, err := f.OpenFile("x", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644); !os.IsExist(err) {
		t.Fatalf("O_CREATE|O_EXCL on existing: %v", err)
	}
}

// go-nfs's SETATTR handler, verbatim apart from the RPC plumbing.
func TestSetFileAttributesApply(t *testing.T) {
	f, b := newTestFS(t)
	writeFile(t, f, "f", bytes.Repeat([]byte("a"), 100))
	size := uint64(10)
	mode := uint32(0o600)
	mt := time.Date(2000, 1, 2, 3, 4, 0, 0, time.UTC)
	uid := uint32(4242) // chown is accepted and ignored
	attrs := &nfs.SetFileAttributes{SetSize: &size, SetMode: &mode, SetMtime: &mt, SetUID: &uid}
	if err := attrs.Apply(f, f, "f"); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	a, err := b.Lookup(fsapi.RootIno, "f")
	if err != nil {
		t.Fatal(err)
	}
	if a.Size != 10 || a.Mode.Perm() != 0o600 || !a.Mtime.Equal(mt) {
		t.Fatalf("attrs not applied: %+v", a)
	}
	// Errors reach the client as-is, so they must be bare *NFSStatusError.
	b.Capacity = 50
	big := uint64(1000)
	err = (&nfs.SetFileAttributes{SetSize: &big}).Apply(f, f, "f")
	se, ok := err.(*nfs.NFSStatusError)
	if !ok || se.NFSStatus != nfs.NFSStatusNoSPC {
		t.Fatalf("want *NFSStatusError NOSPC, got %T %v", err, err)
	}
}

func TestErrorsAreRecognisedByGoNFS(t *testing.T) {
	f, _ := newTestFS(t)
	if _, err := f.Stat("nope"); !os.IsNotExist(err) {
		t.Fatalf("Stat missing: %v", err)
	}
	if _, err := f.Open("nope/x"); !os.IsNotExist(err) {
		t.Fatalf("Open missing: %v", err)
	}
	if err := f.Remove("nope"); !os.IsNotExist(err) {
		t.Fatalf("Remove missing: %v", err)
	}
	if err := f.Rename("nope", "x"); !os.IsNotExist(err) {
		t.Fatalf("Rename missing: %v", err)
	}
	if err := f.MkdirAll("d/e", 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f, "d/e/g", nil)
	err := f.Remove("d/e")
	if !errors.Is(err, syscall.ENOTEMPTY) || nfsStatus(err) != nfs.NFSStatusNotEmpty {
		t.Fatalf("Remove non-empty: %v", err)
	}
	if _, err := f.OpenFile("d", os.O_RDWR, 0); nfsStatus(err) != nfs.NFSStatusIsDir {
		t.Fatalf("open dir for write: %v", err)
	}
	if _, err := f.Stat("d/e/g/h"); nfsStatus(err) != nfs.NFSStatusNotDir {
		t.Fatalf("file as dir: %v", err)
	}
	if err := f.MkdirAll("d/e/g/h", 0o755); nfsStatus(err) != nfs.NFSStatusNotDir {
		t.Fatalf("mkdir under file: %v", err)
	}
	if _, err := f.Stat("d/../etc"); nfsStatus(err) != nfs.NFSStatusInval {
		t.Fatalf("dotdot: %v", err)
	}

	cases := map[error]nfs.NFSStatus{
		os.ErrNotExist:      nfs.NFSStatusNoEnt,
		os.ErrExist:         nfs.NFSStatusExist,
		os.ErrPermission:    nfs.NFSStatusAccess,
		os.ErrInvalid:       nfs.NFSStatusInval,
		syscall.ENOTEMPTY:   nfs.NFSStatusNotEmpty,
		syscall.ENOTDIR:     nfs.NFSStatusNotDir,
		syscall.EISDIR:      nfs.NFSStatusIsDir,
		syscall.ENOSPC:      nfs.NFSStatusNoSPC,
		syscall.EIO:         nfs.NFSStatusIO,
		errors.New("weird"): nfs.NFSStatusIO,
	}
	for in, want := range cases {
		wrapped := errors.Join(errors.New("ctx"), in)
		if got := nfsStatus(wrapped); got != want {
			t.Errorf("nfsStatus(%v) = %v, want %v", in, got, want)
		}
		if pe := pathErr("op", "p", wrapped); nfsStatus(pe) != want {
			t.Errorf("pathErr(%v) lost the code", in)
		}
	}
	if !os.IsNotExist(pathErr("op", "p", errors.Join(errors.New("x"), os.ErrNotExist))) {
		t.Error("wrapped ErrNotExist must satisfy os.IsNotExist after pathErr")
	}
}

func TestDirsSymlinksRename(t *testing.T) {
	f, _ := newTestFS(t)
	if err := f.MkdirAll("a/b/c", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := f.MkdirAll("a/b", 0o750); err != nil { // existing is fine
		t.Fatal(err)
	}
	writeFile(t, f, "a/b/c/f.txt", []byte("data"))
	if err := f.Symlink("../does/not/exist", "a/link"); err != nil {
		t.Fatal(err)
	}
	if tgt, err := f.Readlink("a/link"); err != nil || tgt != "../does/not/exist" {
		t.Fatalf("readlink %q %v", tgt, err)
	}
	// Stat must not follow (dangling) symlinks.
	fi, err := f.Stat("a/link")
	if err != nil || fi.Mode()&os.ModeSymlink == 0 || fi.Size() != int64(len("../does/not/exist")) {
		t.Fatalf("stat symlink: %v %v", fi, err)
	}
	if _, err := f.Readlink("a/b"); nfsStatus(err) != nfs.NFSStatusInval {
		t.Fatalf("readlink dir: %v", err)
	}

	ents, err := f.ReadDir("a")
	if err != nil || len(ents) != 2 || ents[0].Name() != "b" || ents[1].Name() != "link" {
		t.Fatalf("readdir: %v %v", ents, err)
	}
	info := file.GetInfo(ents[0])
	if info == nil || info.Fileid == 0 || info.UID != uint32(os.Getuid()) || info.Nlink < 2 {
		t.Fatalf("sys info: %+v", info)
	}

	if err := f.Rename("a/b/c/f.txt", "a/g.txt"); err != nil {
		t.Fatal(err)
	}
	if string(readFile(t, f, "a/g.txt")) != "data" {
		t.Fatal("rename lost data")
	}
	if err := f.Rename("a/b", "top"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("top/c"); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("a/link"); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("top/c"); err != nil {
		t.Fatal(err)
	}
	if fi, err := f.Stat(""); err != nil || !fi.IsDir() {
		t.Fatalf("root: %v %v", fi, err)
	}
}

func TestChmodChtimesAndFlush(t *testing.T) {
	f, b := newTestFS(t)
	writeFile(t, f, "f", []byte("x"))
	if err := f.Chmod("f", 0o640|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(946782240, 5)
	if err := f.Chtimes("f", mt, mt); err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat("f")
	if fi.Mode() != 0o640 || !fi.ModTime().Equal(mt) {
		t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
	}
	if err := f.Chmod("missing", 0o600); err == nil {
		t.Fatal("chmod missing succeeded")
	} else if se, ok := err.(*nfs.NFSStatusError); !ok || se.NFSStatus != nfs.NFSStatusNoEnt {
		t.Fatalf("chmod missing: %T %v", err, err)
	}
	if err := f.Flush(); err != nil || b.Fsyncs != 1 {
		t.Fatalf("flush: %v, fsyncs %d", err, b.Fsyncs)
	}
	if err := f.Flush(); err != nil || b.Fsyncs != 1 {
		t.Fatal("second flush should have nothing to do")
	}
}

func TestTempFile(t *testing.T) {
	f, _ := newTestFS(t)
	f.MkdirAll("tmp", 0o755)
	fh, err := f.TempFile("tmp", "x-")
	if err != nil {
		t.Fatal(err)
	}
	fh.Write([]byte("t"))
	fh.Close()
	if string(readFile(t, f, fh.Name())) != "t" {
		t.Fatal("tempfile content")
	}
}

func TestConcurrentWriters(t *testing.T) {
	f, _ := newTestFS(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := string(rune('a' + i))
			for j := range 50 {
				fh, err := f.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				fh.Seek(int64(j), io.SeekStart)
				fh.Write([]byte{byte(j)})
				fh.Close()
				f.ReadDir("")
			}
		})
	}
	wg.Wait()
	ents, _ := f.ReadDir("")
	if len(ents) != 8 {
		t.Fatalf("%d entries", len(ents))
	}
}

// ---------------------------------------------------------------- handler

func TestHandles(t *testing.T) {
	f, b := newTestFS(t)
	h := newHandler(f, 0xD15C)
	f.MkdirAll("dir/sub", 0o755)
	writeFile(t, f, "dir/sub/f", []byte("x"))

	root := h.ToHandle(f, nil)
	if ino, err := ParseHandle(0xD15C, root); err != nil || ino != fsapi.RootIno {
		t.Fatalf("root handle: %d %v", ino, err)
	}
	fh := h.ToHandle(f, []string{"dir", "sub", "f"})
	if len(fh) != HandleSize {
		t.Fatalf("handle len %d", len(fh))
	}
	_, p, err := h.FromHandle(fh)
	if err != nil || len(p) != 3 || p[2] != "f" {
		t.Fatalf("FromHandle: %v %v", p, err)
	}

	// A fresh handler (daemon restart) understands the same handle.
	h2 := newHandler(NewFS(b), 0xD15C)
	if _, p2, err := h2.FromHandle(fh); err != nil || len(p2) != 3 {
		t.Fatalf("after restart: %v %v", p2, err)
	}
	// Another disk's handler rejects it.
	h3 := newHandler(NewFS(b), 0xBEEF)
	if _, _, err := h3.FromHandle(fh); !errors.Is(err, ErrStaleHandle) {
		t.Fatalf("other disk: %v", err)
	}
	for _, bad := range [][]byte{nil, {1, 2, 3}, MakeHandle(0xD15C, 0), MakeHandle(0xD15C, 99999)} {
		if _, _, err := h.FromHandle(bad); err == nil {
			t.Fatalf("accepted bad handle %x", bad)
		}
	}

	// Rename: handle follows the inode; InvalidateHandle must not break it.
	if err := f.Rename("dir/sub", "moved"); err != nil {
		t.Fatal(err)
	}
	if err := h.InvalidateHandle(f, fh); err != nil {
		t.Fatal(err)
	}
	if _, p, err := h.FromHandle(fh); err != nil || len(p) != 2 || p[0] != "moved" || p[1] != "f" {
		t.Fatalf("after rename: %v %v", p, err)
	}
	// Remove: stale.
	if err := f.Remove("moved/f"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.FromHandle(fh); !errors.Is(err, ErrStaleHandle) {
		t.Fatalf("after remove: %v", err)
	}
	// Vanished path → stale handle, never a panic or a wrong inode.
	if _, _, err := h.FromHandle(h.ToHandle(f, []string{"nope"})); err == nil {
		t.Fatal("handle for missing path resolved")
	}
	if h.HandleLimit() < 1<<20 {
		t.Fatal("HandleLimit caps READDIR replies; must be large")
	}
}

func TestFSStat(t *testing.T) {
	f, b := newTestFS(t)
	b.Capacity = 10 << 30
	writeFile(t, f, "f", make([]byte, 1<<20))
	h := newHandler(f, 1)
	s := nfs.FSStat{TotalSize: 1 << 62, FreeSize: 1 << 62, AvailableSize: 1 << 62}
	if err := h.FSStat(context.Background(), f, &s); err != nil {
		t.Fatal(err)
	}
	if s.TotalSize != 10<<30 || s.FreeSize != 10<<30-1<<20 || s.AvailableSize != s.FreeSize {
		t.Fatalf("%+v", s)
	}
}

func TestMountAuth(t *testing.T) {
	f, _ := newTestFS(t)
	h := newHandler(f, 1)
	cred := func(uid uint32) []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint32(0)) // stamp
		binary.Write(&b, binary.BigEndian, uint32(5)) // machinename len
		b.WriteString("host1\x00\x00\x00")            // 5 bytes + XDR padding
		binary.Write(&b, binary.BigEndian, uid)
		binary.Write(&b, binary.BigEndian, uint32(20))
		binary.Write(&b, binary.BigEndian, uint32(0))
		return b.Bytes()
	}
	if uid, ok := authSysUID(1, cred(501)); !ok || uid != 501 {
		t.Fatalf("parse: %d %v", uid, ok)
	}
	req := nfs.MountRequest{}
	req.Header.Cred.Flavor = 1
	req.Header.Cred.Body = cred(h.uid + 1)
	if st, _, _ := h.Mount(context.Background(), nil, req); st != nfs.MountStatusErrAcces {
		t.Fatalf("foreign uid mounted: %v", st)
	}
	req.Header.Cred.Body = cred(h.uid)
	if st, fs, _ := h.Mount(context.Background(), nil, req); st != nfs.MountStatusOk || fs == nil {
		t.Fatalf("own uid: %v", st)
	}
	req.Header.Cred.Flavor = 0 // AUTH_NULL: nothing to check
	if st, _, _ := h.Mount(context.Background(), nil, req); st != nfs.MountStatusOk {
		t.Fatalf("auth null: %v", st)
	}
}

func TestListingCache(t *testing.T) {
	f, _ := newTestFS(t)
	h := newHandler(f, 1)
	writeFile(t, f, "a", nil)
	ents, _ := f.ReadDir("")
	v := h.VerifierFor("", ents)
	if got := h.DataForVerifier("", v); len(got) != 1 {
		t.Fatal("cache miss")
	}
	if h.DataForVerifier("other", v) != nil {
		t.Fatal("path mismatch served")
	}
	writeFile(t, f, "b", nil) // any mutation invalidates
	if h.DataForVerifier("", v) != nil {
		t.Fatal("stale listing served")
	}
	// Same names → same verifier, so clients paging an unchanged dir never see BADCOOKIE.
	if v2 := h.VerifierFor("", ents); v2 != v {
		t.Fatal("verifier not deterministic")
	}
}

func TestServeStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := Serve(ctx, memback.New(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !addr.IP.IsLoopback() || addr.Port == 0 {
		t.Fatalf("addr %v", addr)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil { // idempotent
		t.Fatal(err)
	}
	// Port is free again: restart on it.
	_, stop2, err := ServePort(ctx, memback.New(), 7, addr.Port)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // ctx cancellation stops it too
	if err := stop2(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Serve(context.Background(), memback.New(), 0); err == nil {
		t.Fatal("diskID 0 accepted")
	}
}

var _ billy.File = (*billyFile)(nil)
