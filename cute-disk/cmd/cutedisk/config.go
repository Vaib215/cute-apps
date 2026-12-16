package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	appName    = "Cute Disk"
	agentLabel = "com.vaib215.cutedisk.engine" // ~/Library/LaunchAgents plist written by Cute Disk.app
)

// Paths used by the daemon. Dirty (not yet uploaded) data lives under DataDir, which
// macOS never purges; the read cache lives under CacheDir, which it may.
type Paths struct {
	DataDir    string // ~/Library/Application Support/Cute Disk
	CacheDir   string // ~/Library/Caches/Cute Disk
	Config     string // DataDir/config.env  (secrets; 0600)
	Session    string // DataDir/telegram.session
	Socket     string // DataDir/control.sock
	LogFile    string // ~/Library/Logs/Cute Disk.log
	Mountpoint string
}

// defaultPaths uses the standard macOS locations. CUTEDISK_HOME (for tests) puts
// everything, including the mount point, under one directory instead.
func defaultPaths() Paths {
	if h := os.Getenv("CUTEDISK_HOME"); h != "" {
		data := filepath.Join(h, "data")
		return Paths{
			DataDir: data, CacheDir: filepath.Join(h, "cache"),
			Config: filepath.Join(data, "config.env"), Session: filepath.Join(data, "telegram.session"),
			Socket: filepath.Join(data, "control.sock"), LogFile: filepath.Join(h, "cutedisk.log"),
			Mountpoint: filepath.Join(h, appName),
		}
	}
	home, _ := os.UserHomeDir()
	data := filepath.Join(home, "Library", "Application Support", appName)
	return Paths{
		DataDir:    data,
		CacheDir:   filepath.Join(home, "Library", "Caches", appName),
		Config:     filepath.Join(data, "config.env"),
		Session:    filepath.Join(data, "telegram.session"),
		Socket:     filepath.Join(data, "control.sock"),
		LogFile:    filepath.Join(home, "Library", "Logs", appName+".log"),
		Mountpoint: filepath.Join(home, appName),
	}
}

// controlSocket returns the socket path, falling back to a short per-disk path in the
// temp dir when the normal one exceeds the unix-socket limit (104 bytes on macOS).
func (p Paths) controlSocket() string {
	if len(p.Socket) < 100 {
		return p.Socket
	}
	sum := sha256.Sum256([]byte(p.Socket))
	return filepath.Join(os.TempDir(), "cutedisk-"+hex.EncodeToString(sum[:6])+".sock")
}

// keychainMarker exists while the engine is stopped because Keychain access was denied.
func (p Paths) keychainMarker() string { return filepath.Join(p.DataDir, "needs-keychain") }

func (p Paths) wrappedKey() string { return filepath.Join(p.DataDir, "master.wrapped") }
func (p Paths) portFile() string   { return filepath.Join(p.DataDir, "nfs.port") }

// Config is the persisted settings file (KEY=VALUE lines, like .env).
type Config struct {
	AppID      int
	AppHash    string
	BotToken   string
	ChatID     int64
	DiskID     uint64 // random; keychain account + NFS handle namespace
	CacheMaxGB int64
	// MaxPendingGB caps not-yet-uploaded data; past it, copies slow to upload speed.
	MaxPendingGB int64
	Threads      int
	Mountpoint   string
	RemoteDir    string // testing only: store packs in a local folder instead of Telegram
}

func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		m[strings.TrimSpace(k)] = v
	}
	return m, sc.Err()
}

func writeEnvFile(path string, m map[string]string) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# Cute Disk settings. Contains secrets: keep private.\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, m[k])
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c Config) toMap() map[string]string {
	return map[string]string{
		"TG_APP_ID":      strconv.Itoa(c.AppID),
		"TG_APP_HASH":    c.AppHash,
		"TG_BOT_TOKEN":   c.BotToken,
		"TG_CHAT_ID":     strconv.FormatInt(c.ChatID, 10),
		"DISK_ID":        strconv.FormatUint(c.DiskID, 16),
		"CACHE_MAX_GB":   strconv.FormatInt(c.CacheMaxGB, 10),
		"MAX_PENDING_GB": strconv.FormatInt(c.MaxPendingGB, 10),
		"THREADS":        strconv.Itoa(c.Threads),
		"MOUNTPOINT":     c.Mountpoint,
		"REMOTE_DIR":     c.RemoteDir,
	}
}

func configFromMap(m map[string]string) (Config, error) {
	var c Config
	var err error
	need := func(k string) string {
		v := m[k]
		if v == "" && err == nil {
			err = fmt.Errorf("missing %s", k)
		}
		return v
	}
	c.RemoteDir = m["REMOTE_DIR"]
	if c.RemoteDir == "" {
		if c.AppID, _ = strconv.Atoi(need("TG_APP_ID")); c.AppID == 0 && err == nil {
			err = fmt.Errorf("bad TG_APP_ID")
		}
		c.AppHash = need("TG_APP_HASH")
		c.BotToken = need("TG_BOT_TOKEN")
		if c.ChatID, _ = strconv.ParseInt(need("TG_CHAT_ID"), 10, 64); c.ChatID == 0 && err == nil {
			err = fmt.Errorf("bad TG_CHAT_ID")
		}
	}
	if v := m["DISK_ID"]; v != "" {
		c.DiskID, _ = strconv.ParseUint(v, 16, 64)
	}
	c.CacheMaxGB = 20
	if v, e := strconv.ParseInt(m["CACHE_MAX_GB"], 10, 64); e == nil && v > 0 {
		c.CacheMaxGB = v
	}
	c.MaxPendingGB = 20
	if v, e := strconv.ParseInt(m["MAX_PENDING_GB"], 10, 64); e == nil && v > 0 {
		c.MaxPendingGB = v
	}
	c.Threads = 8
	if v, e := strconv.Atoi(m["THREADS"]); e == nil && v > 0 {
		c.Threads = v
	}
	c.Mountpoint = m["MOUNTPOINT"]
	return c, err
}

func loadConfig(p Paths) (Config, error) {
	m, err := readEnvFile(p.Config)
	if os.IsNotExist(err) {
		return Config{}, fmt.Errorf("not set up yet: run `cutedisk init`")
	} else if err != nil {
		return Config{}, err
	}
	c, err := configFromMap(m)
	if err != nil {
		return c, fmt.Errorf("%s: %w", p.Config, err)
	}
	if c.DiskID == 0 {
		return c, fmt.Errorf("%s: missing DISK_ID", p.Config)
	}
	if c.Mountpoint == "" {
		c.Mountpoint = p.Mountpoint
	}
	return c, nil
}

func newDiskID() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	id := binary.LittleEndian.Uint64(b[:])
	if id == 0 {
		id = 1
	}
	return id
}

func keychainAccount(id uint64) string { return "disk-" + strconv.FormatUint(id, 16) }
