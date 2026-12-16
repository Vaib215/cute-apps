// Command cutedisk runs Cute Disk: a read-write disk mounted at ~/Cute Disk whose
// contents are stored encrypted in a private Telegram channel.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/nfsfs"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
	"github.com/Vaib215/cute-apps/cute-disk/internal/tg"
	"github.com/Vaib215/cute-apps/cute-disk/internal/vfs"
)

const version = "1.0.0"

const usage = `Cute Disk %s: a disk on your Mac, stored encrypted in Telegram.

Usage:
  cutedisk setup    [telegram flags] [--password-stdin]   create a new disk
  cutedisk restore  [telegram flags] [--password-stdin]   bring back an existing disk
  cutedisk status                                          show sync state
  cutedisk sync                                            upload everything now and wait
  cutedisk pause | resume                                  pause/resume uploads
  cutedisk gc                                              reclaim space from deleted files
  cutedisk start | stop                                    start/stop the background service
  cutedisk unmount                                         same as stop
  cutedisk is-setup                                        exit 0 if set up
  cutedisk serve                                           run the daemon (launchd does this)

Telegram flags: --app-id N --app-hash H --bot-token T --chat-id ID
  (or --env FILE with TG_APP_ID, TG_APP_HASH, TG_BOT_TOKEN, TG_CHAT_ID)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(2)
	}
	p := defaultPaths()
	p.Socket = p.controlSocket()
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "setup":
		err = cmdSetup(p, args, false)
	case "restore":
		err = cmdSetup(p, args, true)
	case "serve":
		err = cmdServe(p)
	case "status":
		err = cmdStatus(p)
	case "sync", "pause", "resume", "gc":
		var st statusJSON
		timeout := 30 * time.Second
		if cmd == "sync" || cmd == "gc" {
			timeout = 0
			fmt.Fprintf(os.Stderr, "%s…\n", map[string]string{"sync": "Uploading everything", "gc": "Reclaiming space"}[cmd])
		}
		if err = callControl(p.Socket, cmd, timeout, &st); err == nil {
			printStatus(st)
		}
	case "start":
		err = startAgent()
	case "stop", "unmount":
		err = stopAgent(p.Socket)
	case "is-setup":
		if _, e := loadConfig(p); e != nil {
			os.Exit(1)
		}
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// ---------- setup / restore ----------

func cmdSetup(p Paths, args []string, restore bool) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	envFile := fs.String("env", "", "read Telegram settings from this .env file")
	appID := fs.Int("app-id", 0, "")
	appHash := fs.String("app-hash", "", "")
	botToken := fs.String("bot-token", "", "")
	chatID := fs.Int64("chat-id", 0, "")
	remoteDir := fs.String("remote-dir", "", "testing: keep packs in this local folder instead of Telegram")
	pwStdin := fs.Bool("password-stdin", false, "read the password from stdin (one line)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := os.Stat(p.Config); err == nil {
		return fmt.Errorf("already set up (%s exists)", p.Config)
	}

	m := map[string]string{}
	if *envFile != "" {
		var err error
		if m, err = readEnvFile(*envFile); err != nil {
			return err
		}
	}
	set := func(k, v string) {
		if v != "" && v != "0" {
			m[k] = v
		}
	}
	set("TG_APP_ID", strconv.Itoa(*appID))
	set("TG_APP_HASH", *appHash)
	set("TG_BOT_TOKEN", *botToken)
	set("TG_CHAT_ID", strconv.FormatInt(*chatID, 10))
	set("REMOTE_DIR", *remoteDir)
	cfg, err := configFromMap(m)
	if err != nil {
		return err
	}
	cfg.DiskID = newDiskID()
	cfg.Mountpoint = p.Mountpoint

	password, err := getPassword(*pwStdin, !restore)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	log := newLogger(os.Stderr, slog.LevelWarn)
	r, closeRemote, err := openRemote(ctx, cfg, p, log)
	if err != nil {
		return err
	}
	defer closeRemote()

	if err := os.MkdirAll(p.DataDir, 0o700); err != nil {
		return err
	}
	var master []byte
	if restore {
		fmt.Fprintln(os.Stderr, "Downloading the disk index…")
		master, err = vfs.Restore(ctx, r, password, p.DataDir)
		if errors.Is(err, crypt.ErrBadPassword) {
			return errors.New("wrong password")
		}
		if errors.Is(err, remote.ErrNotFound) {
			return errors.New("no Cute Disk found in this channel (use setup to create one)")
		}
		if err != nil {
			return err
		}
	} else {
		if _, err := r.Pinned(ctx); err == nil {
			return errors.New("this channel already holds a Cute Disk: use restore (with its password) instead")
		} else if !errors.Is(err, remote.ErrNotFound) {
			return fmt.Errorf("checking the channel: %w", err)
		}
		if master, err = crypt.NewMasterKey(); err != nil {
			return err
		}
	}
	wrapped, err := crypt.WrapMaster(master, password)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p.wrappedKey(), wrapped, 0o600); err != nil {
		return err
	}
	if err := saveMaster(p, cfg.DiskID, master); err != nil {
		return fmt.Errorf("saving the key to the Keychain: %w", err)
	}

	if !restore {
		// Upload an initial (empty) snapshot right away so `restore` works from minute one.
		keys, err := crypt.FromMaster(master)
		if err != nil {
			return err
		}
		v, err := vfs.Open(vfs.Config{DataDir: p.DataDir, CacheDir: p.CacheDir, Keys: keys, WrappedMaster: wrapped, Remote: r, Logger: log})
		if err != nil {
			return err
		}
		err = v.SyncNow(ctx)
		v.Close()
		if err != nil {
			return fmt.Errorf("first upload: %w", err)
		}
	}
	if err := writeEnvFile(p.Config, cfg.toMap()); err != nil {
		return err
	}
	if restore {
		fmt.Println("Restored. Start Cute Disk to mount it at", cfg.Mountpoint)
	} else {
		fmt.Println("Cute Disk is set up. It will mount at", cfg.Mountpoint)
		fmt.Println("Keep your password safe: without it the data cannot be recovered.")
	}
	return nil
}

// The master key lives in the Keychain. Test homes (CUTEDISK_HOME) keep it in a file
// instead, so rebuilt, unsigned test binaries don't trigger Keychain prompts.
func testKeyFile(p Paths) string {
	if os.Getenv("CUTEDISK_HOME") == "" {
		return ""
	}
	return filepath.Join(p.DataDir, "TEST-ONLY-master.key")
}

func saveMaster(p Paths, diskID uint64, master []byte) error {
	if f := testKeyFile(p); f != "" {
		return os.WriteFile(f, master, 0o600)
	}
	return crypt.SaveToKeychain(keychainAccount(diskID), master)
}

func loadMaster(p Paths, diskID uint64) ([]byte, error) {
	if f := testKeyFile(p); f != "" {
		return os.ReadFile(f)
	}
	return crypt.LoadFromKeychain(keychainAccount(diskID))
}

func getPassword(fromStdin, confirm bool) (string, error) {
	var pw string
	var err error
	if fromStdin {
		pw, err = readLine(os.Stdin)
	} else {
		if pw, err = readPassword("Password: "); err == nil && confirm {
			var again string
			if again, err = readPassword("Repeat password: "); err == nil && again != pw {
				err = errors.New("passwords don't match")
			}
		}
	}
	if err != nil {
		return "", err
	}
	if len(pw) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	return pw, nil
}

func readLine(r io.Reader) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				break
			}
			b.WriteByte(buf[0])
		}
		if err == io.EOF {
			break
		} else if err != nil {
			return "", err
		}
	}
	return strings.TrimRight(b.String(), "\r"), nil
}

func newLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

// openRemote connects to Telegram (or the local test folder).
func openRemote(ctx context.Context, cfg Config, p Paths, log *slog.Logger) (remote.Remote, func(), error) {
	if cfg.RemoteDir != "" {
		d, err := remote.NewDir(cfg.RemoteDir)
		return d, func() {}, err
	}
	c, err := tg.Open(ctx, tg.Config{
		AppID: cfg.AppID, AppHash: cfg.AppHash, BotToken: cfg.BotToken, ChatID: cfg.ChatID,
		SessionPath: p.Session, Threads: cfg.Threads, Logger: log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to Telegram: %w", err)
	}
	return c, func() { c.Close() }, nil
}

// ---------- serve ----------

func cmdServe(p Paths) error {
	cfg, err := loadConfig(p)
	if err != nil {
		return err
	}
	if err := callControl(p.Socket, "status", 2*time.Second, nil); err == nil {
		return errors.New("Cute Disk is already running")
	}
	log := newLogger(daemonLogWriter(p), slog.LevelInfo)
	log.Info("starting", "version", version, "mountpoint", cfg.Mountpoint)

	master, err := loadMaster(p, cfg.DiskID)
	if errors.Is(err, crypt.ErrKeychainDenied) {
		// Exit 0 so launchd (KeepAlive: restart only on failure) doesn't relaunch us into the
		// same prompt again and again. The app sees the marker and offers "Start Disk".
		_ = os.WriteFile(p.keychainMarker(), []byte(time.Now().Format(time.RFC3339)+"\n"), 0o600)
		log.Warn("Keychain access not allowed; stopping until Start Disk is clicked", "err", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("loading the key from the Keychain: %w", err)
	}
	_ = os.Remove(p.keychainMarker())
	keys, err := crypt.FromMaster(master)
	if err != nil {
		return err
	}
	wrapped, err := os.ReadFile(p.wrappedKey())
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Connect to Telegram in the background so the disk mounts even when offline.
	live := newLiveRemote()
	var closeRemote func()
	var remoteMu sync.Mutex
	go func() {
		for backoff := time.Second; ctx.Err() == nil; backoff = min(backoff*2, 2*time.Minute) {
			r, closeFn, err := openRemote(ctx, cfg, p, log)
			if err == nil {
				remoteMu.Lock()
				closeRemote = closeFn
				remoteMu.Unlock()
				live.setInner(r)
				log.Info("connected to storage")
				return
			}
			log.Warn("Telegram not reachable yet; retrying", "err", err, "in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
			}
		}
	}()

	cacheMax := effectiveCacheMax(p, cfg.CacheMaxGB<<30)
	cacheMaxInUse.Store(cacheMax)
	log.Info("limits", "cache_max", human(cacheMax), "max_pending", human(cfg.MaxPendingGB<<30), "keep_free", human(minFree))
	v, err := vfs.Open(vfs.Config{
		DataDir: p.DataDir, CacheDir: p.CacheDir, CacheMax: cacheMax,
		Keys: keys, WrappedMaster: wrapped, Remote: live, Logger: log,
		MaxDirty: cfg.MaxPendingGB << 30, MinFree: minFree,
		CanUpload: func() bool { return !live.isPaused() && live.connected() },
	})
	if err != nil {
		return err
	}

	quit := make(chan struct{})
	var quitOnce sync.Once
	stat := func() statusJSON { return buildStatus(v, live, cfg) }
	stopCtl, err := serveControl(p.Socket, map[string]controlHandler{
		"status": func(context.Context) (any, error) { return stat(), nil },
		"sync": func(c context.Context) (any, error) {
			if live.isPaused() {
				return nil, errPaused
			}
			if err := v.SyncNow(c); err != nil {
				return nil, err
			}
			return stat(), nil
		},
		"pause":  func(context.Context) (any, error) { live.setPaused(true); return stat(), nil },
		"resume": func(context.Context) (any, error) { live.setPaused(false); return stat(), nil },
		"gc": func(c context.Context) (any, error) {
			if err := v.GC(c); err != nil {
				return nil, err
			}
			return stat(), nil
		},
		"quit": func(context.Context) (any, error) {
			quitOnce.Do(func() { close(quit) })
			return stat(), nil
		},
	})
	if err != nil {
		v.Close()
		return err
	}

	// Reuse the previous NFS port so a mount left over from a crash reconnects.
	port := 0
	if b, err := os.ReadFile(p.portFile()); err == nil {
		port, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	addr, stopNFS, err := nfsfs.ServePort(ctx, v, cfg.DiskID, port)
	if err != nil && port != 0 {
		log.Warn("previous NFS port unavailable; using a new one", "port", port, "err", err)
		_ = nfsfs.Unmount(cfg.Mountpoint, true)
		addr, stopNFS, err = nfsfs.Serve(ctx, v, cfg.DiskID)
	}
	if err != nil {
		stopCtl()
		v.Close()
		return err
	}
	_ = os.WriteFile(p.portFile(), []byte(strconv.Itoa(addr.Port)), 0o600)

	if ok, _ := nfsfs.IsMounted(cfg.Mountpoint); !ok {
		if err := checkEmptyMountpoint(cfg.Mountpoint); err != nil {
			stopCtl()
			stopNFS()
			v.Close()
			return err
		}
		if err := nfsfs.Mount(addr, cfg.Mountpoint); err != nil {
			stopCtl()
			stopNFS()
			v.Close()
			return fmt.Errorf("mounting %s: %w", cfg.Mountpoint, err)
		}
	}
	log.Info("mounted", "mountpoint", cfg.Mountpoint, "port", addr.Port)

	// Track batch progress every second, so the baseline is right even between polls.
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				batch.update(remainingBytes(v.Status(), live), live.up.total.Load())
			case <-ctx.Done():
				return
			}
		}
	}()

	// Daily clean-up of space held by deleted/overwritten files.
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if !live.isPaused() {
					if err := v.GC(ctx); err != nil {
						log.Warn("gc", "err", err)
					}
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	select {
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
	case <-quit:
		log.Info("shutting down", "reason", "quit requested")
	}

	// Unmount first (the kernel flushes its write cache to us), then stop serving.
	if err := nfsfs.Unmount(cfg.Mountpoint, false); err != nil {
		log.Warn("disk busy; forcing unmount", "err", err)
		time.Sleep(3 * time.Second)
		_ = nfsfs.Unmount(cfg.Mountpoint, true)
	}
	stopCtl()
	stopNFS()
	// Give in-flight uploads a moment; anything not uploaded stays safely in staging.
	if !live.isPaused() && live.connected() {
		sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = v.SyncNow(sctx)
		scancel()
	}
	cancel()
	err = v.Close()
	remoteMu.Lock()
	if closeRemote != nil {
		closeRemote()
	}
	remoteMu.Unlock()
	log.Info("stopped")
	return err
}

// checkEmptyMountpoint refuses to hide existing files under the mount.
func checkEmptyMountpoint(dir string) error {
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != ".DS_Store" && e.Name() != ".localized" {
			return fmt.Errorf("%s already contains files (e.g. %q); move them elsewhere so the disk doesn't hide them", dir, e.Name())
		}
	}
	return nil
}

// minFree is the free space Cute Disk always leaves on the system disk.
const minFree = 5 << 30

// effectiveCacheMax caps the read cache at half of the space it could use without
// eating into minFree (counting what the cache already holds), so on a nearly full
// Mac the cache can't fill the SSD. Never below 1 GB. Re-evaluated at each start.
func effectiveCacheMax(p Paths, configured int64) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p.DataDir, &st); err != nil {
		return configured
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	var cached int64
	filepath.WalkDir(p.CacheDir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				cached += fi.Size()
			}
		}
		return nil
	})
	budget := (free + cached - minFree) / 2
	return max(1<<30, min(configured, budget))
}

// daemonLogWriter returns where `serve` logs: the terminal when run by hand, else
// ~/Library/Logs/Cute Disk.log (rotated to .old past 10 MB), so logs exist no matter
// how launchd was configured.
func daemonLogWriter(p Paths) io.Writer {
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return os.Stderr
	}
	if err := os.MkdirAll(filepath.Dir(p.LogFile), 0o755); err != nil {
		return os.Stderr
	}
	if fi, err := os.Stat(p.LogFile); err == nil && fi.Size() > 10<<20 {
		_ = os.Rename(p.LogFile, p.LogFile+".old")
	}
	f, err := os.OpenFile(p.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return os.Stderr
	}
	return f
}

// ---------- status ----------

type statusJSON struct {
	Version         string     `json:"version"`
	State           string     `json:"state"`
	Mounted         bool       `json:"mounted"`
	Mountpoint      string     `json:"mountpoint"`
	UsedBytes       int64      `json:"used_bytes"`
	DirtyBytes      int64      `json:"dirty_bytes"`
	UploadingBytes  int64      `json:"uploading_bytes"`
	UploadRateBps   int64      `json:"upload_rate_bps"`
	DownloadRateBps int64      `json:"download_rate_bps"`
	CacheBytes      int64      `json:"cache_bytes"`
	CacheMaxBytes   int64      `json:"cache_max_bytes"`
	Packs           int        `json:"packs"`
	LastUpload      *time.Time `json:"last_upload"`
	LastSnapshot    *time.Time `json:"last_snapshot"`
	LastError       string     `json:"last_error"`
	ErrorAt         *time.Time `json:"error_at"`  // when last_error first appeared
	Throttled       bool       `json:"throttled"` // copies are slowed to upload speed
	BatchDoneBytes  int64      `json:"batch_done_bytes"`
	BatchTotalBytes int64      `json:"batch_total_bytes"` // 0 when nothing is waiting
	EtaSeconds      *int64     `json:"eta_seconds"`       // null when unknown
}

// cacheMaxInUse is the effective cache limit chosen at start (for status).
var cacheMaxInUse atomic.Int64

// batchTracker turns "bytes still waiting" into progress for the current batch: a
// batch starts when something is waiting and ends when nothing is. done counts bytes
// sent since the batch began; remaining excludes the part of the in-flight pack that
// is already sent, so done+remaining stays steady and the bar doesn't jump back.
type batchTracker struct {
	mu     sync.Mutex
	active bool
	up0    int64
	total  int64
	start  time.Time
}

// update returns bytes done and the batch total, plus the batch's average upload speed
// (0 until it has run a few seconds), which gives a steadier time-left than the
// 10-second rate that dips between packs.
func (b *batchTracker) update(remaining, upTotal int64) (done, total, avgBps int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining <= 0 {
		b.active = false
		return 0, 0, 0
	}
	if !b.active {
		b.active, b.up0, b.total, b.start = true, upTotal, 0, time.Now()
	}
	done = upTotal - b.up0
	if t := done + remaining; t > b.total {
		b.total = t
	}
	if el := time.Since(b.start); el >= 5*time.Second && done > 0 {
		avgBps = int64(float64(done) / el.Seconds())
	}
	return min(done, b.total), b.total, avgBps
}

var batch batchTracker

// pendingBytes is data not yet safely uploaded. The pack being uploaded is built from
// blocks that stay dirty until it's committed, so UploadingBytes is (about) a subset of
// DirtyBytes: take the larger, never the sum.
func pendingBytes(s vfs.Status) int64 { return max(s.DirtyBytes, s.UploadingBytes) }

// remainingBytes is what still has to be sent for the current batch.
func remainingBytes(s vfs.Status, live *liveRemote) int64 {
	return max(0, pendingBytes(s)-live.inflight.Load())
}

// errClock remembers when the current error message first appeared.
var errClock struct {
	sync.Mutex
	msg string
	at  time.Time
}

func errorSince(msg string) *time.Time {
	errClock.Lock()
	defer errClock.Unlock()
	if msg == "" {
		errClock.msg = ""
		return nil
	}
	if msg != errClock.msg {
		errClock.msg, errClock.at = msg, time.Now()
	}
	t := errClock.at
	return &t
}

func buildStatus(v *vfs.FS, live *liveRemote, cfg Config) statusJSON {
	s := v.Status()
	st := statusJSON{
		Version: version, Mountpoint: cfg.Mountpoint,
		DirtyBytes: s.DirtyBytes, UploadingBytes: s.UploadingBytes,
		UploadRateBps: live.up.rate(), DownloadRateBps: live.down.rate(),
		CacheBytes: s.CacheBytes, CacheMaxBytes: cacheMaxInUse.Load(), Packs: s.Packs,
		LastError: s.LastError, Throttled: s.Throttled,
	}
	st.Mounted, _ = nfsfs.IsMounted(cfg.Mountpoint)
	if fsst, err := v.StatFS(); err == nil {
		st.UsedBytes = int64(fsst.TotalBytes - fsst.FreeBytes)
	}
	if !s.LastUpload.IsZero() {
		t := s.LastUpload
		st.LastUpload = &t
	}
	if !s.LastSnapshot.IsZero() {
		t := s.LastSnapshot
		st.LastSnapshot = &t
	}
	pending := pendingBytes(s) > 0
	remaining := remainingBytes(s, live)
	var avg int64
	st.BatchDoneBytes, st.BatchTotalBytes, avg = batch.update(remaining, live.up.total.Load())
	// Time left only once the batch has a few seconds of history (avg > 0): a guess from
	// the first second's trickle can read "41 hours".
	if r := avg; r > 0 && remaining > 0 {
		eta := (remaining + r - 1) / r
		st.EtaSeconds = &eta
	}
	st.ErrorAt = errorSince(st.LastError)
	recentErr := st.ErrorAt != nil && time.Since(*st.ErrorAt) < 10*time.Minute
	switch {
	case live.isPaused():
		st.State = "paused"
	case !live.connected() || (live.recentNetErr() && pending):
		st.State = "offline"
		if st.LastError == "" && !live.connected() {
			st.LastError = errOffline.Error()
			st.ErrorAt = errorSince(st.LastError)
		}
	case recentErr:
		st.State = "error"
	case pending:
		st.State = "uploading"
	default:
		st.State = "synced"
	}
	return st
}

func cmdStatus(p Paths) error {
	var st statusJSON
	if err := callControl(p.Socket, "status", 5*time.Second, &st); err != nil {
		return err
	}
	printStatus(st)
	return nil
}

func printStatus(st statusJSON) {
	line := map[string]string{
		"synced": "✅ All synced", "uploading": "⬆️  Uploading", "paused": "⏸  Uploads paused",
		"offline": "📴 Offline: will retry", "error": "⚠️  Problem", "starting": "… Starting",
	}[st.State]
	fmt.Println(line)
	mounted := "not mounted"
	if st.Mounted {
		mounted = "mounted"
	}
	fmt.Printf("  Disk:      %s (%s)\n", st.Mountpoint, mounted)
	fmt.Printf("  Used:      %s\n", human(st.UsedBytes))
	if w := max(st.DirtyBytes, st.UploadingBytes); w > 0 {
		fmt.Printf("  Waiting:   %s to upload\n", human(w))
	}
	if st.BatchTotalBytes > 0 {
		line := fmt.Sprintf("  Progress:  %d%%", st.BatchDoneBytes*100/st.BatchTotalBytes)
		if st.EtaSeconds != nil {
			line += " · about " + (time.Duration(*st.EtaSeconds) * time.Second).String() + " left"
		}
		fmt.Println(line)
	}
	if st.Throttled {
		fmt.Println("  Note:      copies are slowed down until uploads catch up")
	}
	if st.UploadRateBps > 0 || st.DownloadRateBps > 0 {
		fmt.Printf("  Speed:     ↑ %s/s  ↓ %s/s\n", human(st.UploadRateBps), human(st.DownloadRateBps))
	}
	fmt.Printf("  Cache:     %s of %s\n", human(st.CacheBytes), human(st.CacheMaxBytes))
	if st.LastSnapshot != nil {
		fmt.Printf("  Backed up: %s ago\n", time.Since(*st.LastSnapshot).Round(time.Second))
	}
	if st.LastError != "" {
		fmt.Printf("  Error:     %s\n", st.LastError)
	}
}

func human(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%d B", n)
	}
	f, unit := float64(n), "KMGTP"
	i := -1
	for f >= u && i < len(unit)-1 {
		f /= u
		i++
	}
	return fmt.Sprintf("%.1f %cB", f, unit[i])
}
