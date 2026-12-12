package tg

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

const MiB = 1 << 20

func TestPlanWindows(t *testing.T) {
	for _, tt := range []struct {
		name      string
		off, n    int64
		want      []window
		wantCount int // if want is nil
	}{
		{name: "empty", off: 10, n: 0},
		{name: "tiny at start", off: 0, n: 1, want: []window{{Offset: 0, Limit: 4096, Skip: 0, N: 1, Dst: 0}}},
		{name: "tiny unaligned", off: 5000, n: 10, want: []window{{Offset: 4096, Limit: 4096, Skip: 904, N: 10, Dst: 0}}},
		{name: "straddles 4k", off: 4090, n: 10, want: []window{{Offset: 0, Limit: 8192, Skip: 4090, N: 10, Dst: 0}}},
		{name: "straddles 8k boundary in middle", off: 8190, n: 4, want: []window{{Offset: 0, Limit: 16384, Skip: 8190, N: 4, Dst: 0}}},
		{name: "exact 1MiB block", off: MiB, n: MiB, want: []window{{Offset: MiB, Limit: MiB, Skip: 0, N: MiB, Dst: 0}}},
		{name: "crosses 1MiB boundary by 2 bytes", off: MiB - 1, n: 2, want: []window{
			{Offset: MiB - 4096, Limit: 4096, Skip: 4095, N: 1, Dst: 0},
			{Offset: MiB, Limit: 4096, Skip: 0, N: 1, Dst: 1},
		}},
		{name: "half to half", off: MiB / 2, n: MiB, want: []window{
			{Offset: MiB / 2, Limit: MiB / 2, Skip: 0, N: MiB / 2, Dst: 0},
			{Offset: MiB, Limit: MiB / 2, Skip: 0, N: MiB / 2, Dst: MiB / 2},
		}},
		{name: "spans 3 blocks", off: MiB - 100, n: MiB + 200, want: []window{
			{Offset: MiB - 4096, Limit: 4096, Skip: 3996, N: 100, Dst: 0},
			{Offset: MiB, Limit: MiB, Skip: 0, N: MiB, Dst: 100},
			{Offset: 2 * MiB, Limit: 4096, Skip: 0, N: 100, Dst: MiB + 100},
		}},
		{name: "whole 64MiB", off: 0, n: 64 * MiB, wantCount: 64},
		{name: "ends at odd EOF", off: 70*MiB - 12345, n: 12345, want: []window{
			{Offset: 70*MiB - 16384, Limit: 16384, Skip: 16384 - 12345, N: 12345, Dst: 0},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := planWindows(tt.off, tt.n)
			if tt.want != nil && !slices.Equal(got, tt.want) {
				t.Fatalf("got %+v\nwant %+v", got, tt.want)
			}
			if tt.want == nil && len(got) != tt.wantCount {
				t.Fatalf("got %d windows, want %d", len(got), tt.wantCount)
			}
			checkPlan(t, tt.off, tt.n, got)
		})
	}
}

// checkPlan verifies the windows are legal and cover [off, off+n) exactly once.
func checkPlan(t *testing.T, off, n int64, ws []window) {
	t.Helper()
	var next int64
	for _, w := range ws {
		if !w.valid() {
			t.Fatalf("illegal window %+v", w)
		}
		if w.Skip < 0 || w.N <= 0 || w.Skip+w.N > w.Limit {
			t.Fatalf("bad slice in window %+v", w)
		}
		if w.Dst != next || w.Offset+int64(w.Skip) != off+w.Dst {
			t.Fatalf("window %+v not contiguous (next %d)", w, next)
		}
		next += int64(w.N)
	}
	if next != n {
		t.Fatalf("covered %d bytes, want %d", next, n)
	}
}

func TestPlanWindowsRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		off := r.Int64N(80 * MiB)
		var n int64
		switch r.IntN(3) {
		case 0:
			n = r.Int64N(64) + 1
		case 1:
			n = r.Int64N(2*MiB) + 1
		default:
			n = r.Int64N(10*MiB) + 1
		}
		checkPlan(t, off, n, planWindows(off, n))
	}
}

func TestChatIDConversion(t *testing.T) {
	for _, tt := range []struct {
		chat int64
		ch   int64
		ok   bool
	}{
		{-1001234567890, 1234567890, true},
		{-1000000000001, 1, true},
		{-1002147483648, 2147483648, true},
		{-1000000000000, 0, false},
		{-123456, 0, false},
		{123456, 0, false},
		{0, 0, false},
	} {
		got, err := channelIDFromChatID(tt.chat)
		if (err == nil) != tt.ok || got != tt.ch {
			t.Errorf("channelIDFromChatID(%d) = %d, %v; want %d ok=%v", tt.chat, got, err, tt.ch, tt.ok)
		}
		if tt.ok && chatIDFromChannelID(got) != tt.chat {
			t.Errorf("round trip of %d failed", tt.chat)
		}
	}
}

func TestParseRef(t *testing.T) {
	for _, tt := range []struct {
		ref remote.Ref
		id  int
		ok  bool
	}{
		{"1", 1, true}, {"123456", 123456, true}, {"2147483647", 2147483647, true},
		{"0", 0, false}, {"-5", 0, false}, {"", 0, false}, {"12a", 0, false},
		{" 12", 0, false}, {"2147483648", 0, false}, {"1.5", 0, false},
	} {
		got, err := parseRef(tt.ref)
		if (err == nil) != tt.ok || got != tt.id {
			t.Errorf("parseRef(%q) = %d, %v", tt.ref, got, err)
		}
		if tt.ok && formatRef(got) != tt.ref {
			t.Errorf("formatRef(%d) = %q", got, formatRef(got))
		}
	}
}

func TestBatches(t *testing.T) {
	seq := func(n int) []int {
		s := make([]int, n)
		for i := range s {
			s[i] = i + 1
		}
		return s
	}
	for _, n := range []int{0, 1, 99, 100, 101, 250, 300} {
		b := batches(seq(n), 100)
		if want := (n + 99) / 100; len(b) != want {
			t.Fatalf("n=%d: %d batches, want %d", n, len(b), want)
		}
		var all []int
		for _, x := range b {
			if len(x) == 0 || len(x) > 100 {
				t.Fatalf("n=%d: batch of %d", n, len(x))
			}
			all = append(all, x...)
		}
		if !slices.Equal(all, seq(n)) && n > 0 {
			t.Fatalf("n=%d: batches lost order/items", n)
		}
	}
	// Appending to a batch must not clobber the next one.
	b := batches([]int{1, 2, 3}, 2)
	_ = append(b[0], 99)
	if b[1][0] != 3 {
		t.Fatal("batch aliasing")
	}
}

func TestBotIDFromToken(t *testing.T) {
	if id, err := botIDFromToken("123456:AA-bb_cc"); err != nil || id != 123456 {
		t.Fatalf("got %d %v", id, err)
	}
	for _, bad := range []string{"", "abc:def", "123456", ":x", "-1:x"} {
		_, err := botIDFromToken(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if bad != "" && bytes.Contains([]byte(err.Error()), []byte(bad)) {
			t.Errorf("error echoes token: %v", err)
		}
	}
}

// fakeTG serves a blob with Telegram's getFile rules.
type fakeTG struct {
	data      []byte
	fileRef   atomic.Int32 // current valid reference
	deleted   atomic.Bool
	fetches   atomic.Int32
	parts     atomic.Int32
	maxActive atomic.Int32
	active    atomic.Int32
}

func (f *fakeTG) loc() docLoc {
	return docLoc{ID: 7, AccessHash: 9, FileReference: []byte{byte(f.fileRef.Load())}, DC: 2, Size: int64(len(f.data))}
}

func (f *fakeTG) getPart(ctx context.Context, loc docLoc, offset int64, limit int) ([]byte, error) {
	f.parts.Add(1)
	a := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		m := f.maxActive.Load()
		if a <= m || f.maxActive.CompareAndSwap(m, a) {
			break
		}
	}
	w := window{Offset: offset, Limit: limit}
	if !w.valid() {
		return nil, tgerr.New(400, "LIMIT_INVALID")
	}
	if loc.FileReference[0] != byte(f.fileRef.Load()) {
		return nil, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	}
	if offset >= int64(len(f.data)) {
		return nil, nil
	}
	end := min(offset+int64(limit), int64(len(f.data)))
	return slices.Clone(f.data[offset:end]), nil
}

func (f *fakeTG) fetchMessage(ctx context.Context, msgID int) (docLoc, error) {
	f.fetches.Add(1)
	if msgID != 42 || f.deleted.Load() {
		return docLoc{}, remote.ErrNotFound
	}
	return f.loc(), nil
}

func newFake(t *testing.T, size int) (*Client, *fakeTG) {
	t.Helper()
	f := &fakeTG{data: make([]byte, size)}
	r := rand.New(rand.NewPCG(3, 4))
	for i := range f.data {
		f.data[i] = byte(r.Uint32())
	}
	c := newClient(Config{Threads: 4, Logger: slog.New(slog.DiscardHandler)})
	c.getPart = f.getPart
	c.fetchMessage = f.fetchMessage
	return c, f
}

func TestGetRanges(t *testing.T) {
	size := 5*MiB + 12345
	c, f := newFake(t, size)
	ctx := context.Background()
	r := rand.New(rand.NewPCG(5, 6))
	ranges := [][2]int64{
		{0, 1}, {0, int64(size)}, {MiB - 1, 2}, {MiB - 3, 2*MiB + 6},
		{int64(size) - 1, 1}, {int64(size) - 5000, 5000}, {4096, 4096}, {123, 0},
	}
	for range 50 {
		off := r.Int64N(int64(size))
		ranges = append(ranges, [2]int64{off, r.Int64N(int64(size)-off) + 1})
	}
	for _, rg := range ranges {
		got, err := c.Get(ctx, "42", rg[0], rg[1])
		if err != nil {
			t.Fatalf("Get(%d,%d): %v", rg[0], rg[1], err)
		}
		if !bytes.Equal(got, f.data[rg[0]:rg[0]+rg[1]]) {
			t.Fatalf("Get(%d,%d): data mismatch", rg[0], rg[1])
		}
	}
	if n := f.fetches.Load(); n != 1 {
		t.Errorf("message fetched %d times, want 1 (cached)", n)
	}
	if m := f.maxActive.Load(); m > 4 {
		t.Errorf("%d parts in flight, limit 4", m)
	}

	if _, err := c.Get(ctx, "42", int64(size)-10, 11); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("read past EOF: %v", err)
	}
	if _, err := c.Get(ctx, "42", -1, 1); err == nil {
		t.Error("negative offset accepted")
	}
	if _, err := c.Get(ctx, "nope", 0, 1); err == nil {
		t.Error("bad ref accepted")
	}
}

func TestGetSmallRangeIsCheap(t *testing.T) {
	c, f := newFake(t, 3*MiB)
	if _, err := c.Get(context.Background(), "42", MiB+100, 50); err != nil {
		t.Fatal(err)
	}
	if n := f.parts.Load(); n != 1 {
		t.Fatalf("%d part requests, want 1", n)
	}
}

func TestGetFileReferenceExpired(t *testing.T) {
	c, f := newFake(t, 3*MiB)
	ctx := context.Background()
	if _, err := c.Get(ctx, "42", 0, 10); err != nil {
		t.Fatal(err)
	}
	f.fileRef.Store(1) // cached reference is now stale
	got, err := c.Get(ctx, "42", 0, int64(len(f.data)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, f.data) {
		t.Fatal("data mismatch after refresh")
	}
	// 1 initial fetch; concurrent workers that hit the stale reference share
	// refreshes via singleflight, so far fewer than one per part.
	if n := f.fetches.Load(); n < 2 || n > 4 {
		t.Errorf("%d message fetches", n)
	}
}

func TestGetNotFound(t *testing.T) {
	c, f := newFake(t, MiB)
	ctx := context.Background()
	if _, err := c.Get(ctx, "41", 0, 1); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("unknown message: %v", err)
	}
	if _, err := c.Get(ctx, "42", 0, 1); err != nil {
		t.Fatal(err)
	}
	// Deleted remotely while cached: the reference stops working, the
	// refresh finds the message gone.
	f.deleted.Store(true)
	f.fileRef.Store(5)
	if _, err := c.Get(ctx, "42", 0, 1); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("deleted message: %v", err)
	}
	// Deleted through Delete: cache entry dropped.
	c.dropLoc(42)
	if _, err := c.Get(ctx, "42", 0, 1); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("after drop: %v", err)
	}
}

func TestGetCanceled(t *testing.T) {
	c, _ := newFake(t, 4*MiB)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Get(ctx, "42", 0, 4*MiB); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestIsTransient(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{io.EOF, true},
		{rpc.ErrResultLost, true},
		{tgerr.New(500, "INTERNAL"), true},
		{tgerr.New(-503, "Timeout"), true},
		{tgerr.New(400, "FILE_REFERENCE_EXPIRED"), false},
		{tgerr.New(420, "FLOOD_WAIT_3"), false},
		{remote.ErrNotFound, false},
		{context.DeadlineExceeded, true},
	} {
		if got := isTransient(ctx, tt.err); got != tt.want {
			t.Errorf("isTransient(%v) = %v", tt.err, got)
		}
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if isTransient(done, io.EOF) {
		t.Error("retrying after cancellation")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLimiter(3*time.Second, 2)
	l.now = func() time.Time { return now }
	if d := l.reserve(); d != 0 {
		t.Fatal(d)
	}
	if d := l.reserve(); d != 0 {
		t.Fatal(d)
	}
	if d := l.reserve(); d != 3*time.Second {
		t.Fatalf("third: %v", d)
	}
	if d := l.reserve(); d != 6*time.Second {
		t.Fatalf("fourth: %v", d)
	}
	now = now.Add(time.Minute)
	if d := l.reserve(); d != 0 {
		t.Fatalf("after refill: %v", d)
	}
	if d := l.reserve(); d != 0 {
		t.Fatalf("burst capped at 2: %v", d)
	}
	if d := l.reserve(); d == 0 {
		t.Fatal("burst exceeded")
	}
}

func TestSentMessage(t *testing.T) {
	doc := &tg.MessageMediaDocument{Document: &tg.Document{ID: 1, AccessHash: 2, FileReference: []byte{3}, DCID: 4, Size: 5}}
	upd := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateMessageID{ID: 77, RandomID: 999},
		&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 76}},
		&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 77, Media: doc}},
	}}
	id, m := sentMessage(upd, 999)
	if id != 77 {
		t.Fatalf("id %d", id)
	}
	d, ok := docFromMessage(m)
	if !ok || d.ID != 1 || d.AccessHash != 2 || d.DC != 4 || d.Size != 5 {
		t.Fatalf("doc %+v %v", d, ok)
	}

	svc := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdatePinnedChannelMessages{Pinned: true, Messages: []int{77}},
		&tg.UpdateNewChannelMessage{Message: &tg.MessageService{ID: 78, Action: &tg.MessageActionPinMessage{}}},
	}}
	if got := pinServiceMessages(svc); !slices.Equal(got, []int{78}) {
		t.Fatalf("service messages %v", got)
	}
}

func TestSessionStorePerms(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	p := filepath.Join(dir, "session.json")
	s, err := newSessionStore(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.LoadSession(ctx); err == nil {
		t.Fatal("empty store loaded")
	}
	if err := s.StoreSession(ctx, []byte("x")); err != nil {
		t.Fatal(err)
	}
	b, err := s.LoadSession(ctx)
	if err != nil || string(b) != "x" {
		t.Fatalf("%q %v", b, err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, p: 0o600} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v", path, st.Mode().Perm(), want)
		}
	}
	// Concurrent stores leave one complete file and no temp files.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() { _ = s.StoreSession(ctx, bytes.Repeat([]byte{byte('a' + i)}, 1000)) })
	}
	wg.Wait()
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
}
