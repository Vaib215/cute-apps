package tg

// Live test against real Telegram. Runs only when TG_APP_ID, TG_APP_HASH,
// TG_BOT_TOKEN and TG_CHAT_ID are set, from the environment or from the
// project's .env file (environment wins). Optional TG_SESSION sets the session
// file (default: <user cache dir>/cute-disk-test/tg-session.json).
//
//	go test -run TestLive -v -timeout 30m ./internal/tg/

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

var liveKeys = []string{"TG_APP_ID", "TG_APP_HASH", "TG_BOT_TOKEN", "TG_CHAT_ID"}

// liveEnv returns the live settings, reading <module root>/.env for keys not
// in the environment. Values are never printed.
func liveEnv(t *testing.T) map[string]string {
	t.Helper()
	env := map[string]string{}
	_, file, _, _ := runtime.Caller(0)
	if f, err := os.Open(filepath.Join(filepath.Dir(file), "..", "..", ".env")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			env[strings.TrimSpace(k)] = v
		}
	}
	for _, k := range append(liveKeys, "TG_SESSION") {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env[k] = v
		}
	}
	var missing []string
	for _, k := range liveKeys {
		if env[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		t.Skipf("live Telegram test skipped: %s not set (env or .env); get api_id/api_hash at https://my.telegram.org", strings.Join(missing, ", "))
	}
	return env
}

func TestLive(t *testing.T) {
	if os.Getenv("TG_LIVE") != "1" {
		t.Skip("live Telegram test: run with TG_LIVE=1")
	}
	env := liveEnv(t)
	appID, err := strconv.Atoi(env["TG_APP_ID"])
	if err != nil {
		t.Fatal("TG_APP_ID is not a number")
	}
	chatID, err := strconv.ParseInt(env["TG_CHAT_ID"], 10, 64)
	if err != nil {
		t.Fatal("TG_CHAT_ID is not a number")
	}
	sess := env["TG_SESSION"]
	if sess == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		sess = filepath.Join(dir, "cute-disk-test", "tg-session.json")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	start := time.Now()
	c, err := Open(ctx, Config{
		AppID: appID, AppHash: env["TG_APP_HASH"], BotToken: env["TG_BOT_TOKEN"],
		ChatID: chatID, SessionPath: sess, Logger: logger, Threads: liveThreads(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()
	t.Logf("open: %v", time.Since(start))

	const size = 70 << 20
	data := make([]byte, size)
	if _, err := crand.Read(data); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	ref, err := c.Put(ctx, "cute-disk-live-test.bin", bytes.NewReader(data), size)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	el := time.Since(start)
	t.Logf("put %d MiB as %s in %v (%.1f MiB/s)", size>>20, ref, el, float64(size>>20)/el.Seconds())
	defer func() {
		// Best effort cleanup if the test failed before Delete.
		_ = c.Delete(context.Background(), []remote.Ref{ref})
	}()

	check := func(off, n int64) {
		t.Helper()
		got, err := c.Get(ctx, ref, off, n)
		if err != nil {
			t.Fatalf("Get(%d,%d): %v", off, n, err)
		}
		if !bytes.Equal(got, data[off:off+n]) {
			t.Fatalf("Get(%d,%d): data mismatch", off, n)
		}
	}
	// Forget the cached location so Get exercises channels.getMessages.
	c.dropLoc(mustID(t, ref))
	const MiB = 1 << 20
	for _, r := range [][2]int64{
		{0, 1}, {MiB - 1, 2}, {MiB - 4096, 8192}, {3*MiB + 17, 5 * MiB}, {size - 1, 1},
		{size - 100000, 100000}, {12345, 0}, {40*MiB - 3, 1},
	} {
		check(r[0], r[1])
	}
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
	for range 10 {
		off := rng.Int64N(size)
		check(off, rng.Int64N(min(size-off, 3*MiB))+1)
	}
	start = time.Now()
	check(0, size)
	el = time.Since(start)
	t.Logf("full get in %v (%.1f MiB/s)", el, float64(size>>20)/el.Seconds())

	// Forced stale file reference: Get must refresh it.
	c.locMu.Lock()
	l := c.locs[mustID(t, ref)]
	l.FileReference = []byte("stale")
	c.locs[mustID(t, ref)] = l
	c.locMu.Unlock()
	check(5*MiB, 1000)

	// Pin round trip, keeping the previous pin to restore it.
	prev, prevErr := c.Pinned(ctx)
	if prevErr != nil && !errors.Is(prevErr, remote.ErrNotFound) {
		t.Fatalf("Pinned: %v", prevErr)
	}
	if err := c.SetPinned(ctx, ref); err != nil {
		t.Fatalf("SetPinned: %v", err)
	}
	if got, err := c.Pinned(ctx); err != nil || got != ref {
		t.Fatalf("Pinned = %q, %v; want %q", got, err, ref)
	}
	if prevErr == nil {
		if err := c.SetPinned(ctx, prev); err != nil {
			t.Logf("restoring previous pin %s: %v", prev, err)
		}
	}

	if err := c.Delete(ctx, []remote.Ref{ref}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := c.Get(ctx, ref, 0, 1); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("Get after Delete: %v, want ErrNotFound", err)
	}
	if err := c.Delete(ctx, []remote.Ref{ref}); err != nil {
		t.Fatalf("Delete of missing ref: %v", err)
	}
	if prevErr != nil {
		if _, err := c.Pinned(ctx); !errors.Is(err, remote.ErrNotFound) {
			t.Logf("Pinned after deleting the only pin: %v", err)
		}
	}
}

func mustID(t *testing.T, ref remote.Ref) int {
	id, err := parseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// liveThreads lets TG_THREADS tune parallelism when measuring throughput.
func liveThreads() int {
	n, _ := strconv.Atoi(os.Getenv("TG_THREADS"))
	return n
}
