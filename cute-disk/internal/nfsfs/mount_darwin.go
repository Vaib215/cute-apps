package nfsfs

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// MountOptions are the mount_nfs options used by Mount (port/mountport are added).
//
//   - vers=3,tcp: go-nfs speaks NFSv3 over TCP; there is no portmapper, hence the
//     explicit port and mountport.
//   - locallocks: flock/fcntl locks work, enforced locally only (NLM isn't served).
//   - rsize/wsize 1 MiB: big transfers (go-nfs advertises up to 1 GiB).
//   - nfc: names reach the server in Unicode NFC whatever form the app used, so
//     "é" typed in Terminal and in Finder name the same file.
//   - noquota: no RQUOTA server here; avoids quota RPCs.
//   - hard,intr: never silently drop writes when the daemon is slow (it may be
//     fetching from Telegram), but let Ctrl-C interrupt a stuck process. macOS
//     shows its "server not responding" dialog if the daemon dies.
//   - inet: IPv4 only; the server listens on 127.0.0.1 and "*.localhost" names
//     resolve to ::1 first.
var MountOptions = []string{
	"vers=3", "tcp", "inet", "locallocks", "rsize=1048576", "wsize=1048576",
	"nfc", "noquota", "hard", "intr",
}

const mountNFS = "/sbin/mount_nfs"

// ExportPath is the path in the NFS URL. Any path maps to the disk root.
const ExportPath = "/"

// Mount mounts the server at addr on mountpoint (created if missing) as the
// current user; no root needed as long as the user owns mountpoint.
//
// What Finder shows: the volume (window title, Get Info, path bar, desktop
// icon) is named after the mount point's last component, so mount at
// ".../Cute Disk". Finder's sidebar lists network mounts under Locations by
// *server name*, so for a loopback addr the server is addressed as
// "<mount point name>.localhost" (macOS resolves every *.localhost name to
// loopback without /etc/hosts), giving a "Cute Disk.localhost" sidebar entry
// rather than "127.0.0.1". If that name does not resolve, the IP is used.
func Mount(addr *net.TCPAddr, mountpoint string) error {
	if addr == nil {
		return errors.New("nfsfs: nil address")
	}
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		return fmt.Errorf("nfsfs: mount point: %w", err)
	}
	if ok, err := IsMounted(mountpoint); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("nfsfs: %s is already mounted", mountpoint)
	}
	opts := strings.Join(append([]string{
		fmt.Sprintf("port=%d", addr.Port), fmt.Sprintf("mountport=%d", addr.Port),
	}, MountOptions...), ",")
	ip := addr.IP
	if ip == nil || ip.IsUnspecified() {
		ip = net.IPv4(127, 0, 0, 1)
	}
	hosts := []string{ip.String()}
	if ip.IsLoopback() {
		if name := hostLabel(filepath.Base(mountpoint)); name != "" {
			hosts = []string{name + ".localhost", ip.String()}
		}
	}
	var err error
	for _, host := range hosts {
		cmd := exec.Command(mountNFS, "-o", opts, host+":"+ExportPath, mountpoint)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if rerr := cmd.Run(); rerr != nil {
			err = fmt.Errorf("nfsfs: mount_nfs %s: %v: %s", host, rerr, strings.TrimSpace(out.String()))
			continue
		}
		return nil
	}
	return err
}

// hostLabel turns a volume name into a host label for the sidebar: letters,
// digits, spaces, '-' and '_' are kept; anything else is dropped.
func hostLabel(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	s := strings.TrimSpace(b.String())
	if len(s) > 63 {
		s = s[:63]
	}
	return s
}

// Unmount unmounts mountpoint. force also unmounts when files are open or the
// server is gone. Unmounting something that isn't mounted is not an error.
func Unmount(mountpoint string, force bool) error {
	ok, err := IsMounted(mountpoint)
	if err != nil || !ok {
		return err
	}
	mp, err := canonical(mountpoint)
	if err != nil {
		return err
	}
	flags := 0
	if force {
		flags = mntForce
	}
	// Retry briefly: right after use, Spotlight/Finder may still hold the volume.
	var last error
	for range 10 {
		if last = syscall.Unmount(mp, flags); last == nil {
			return nil
		}
		if !errors.Is(last, syscall.EBUSY) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Fall back to the CLI, which knows a few more tricks (e.g. via diskarbitration).
	args := []string{mp}
	if force {
		args = []string{"-f", mp}
	}
	if out, err := exec.Command("/sbin/umount", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("nfsfs: unmount %s: %v (%s)", mp, last, strings.TrimSpace(string(out)))
	}
	return nil
}

// IsMounted reports whether a filesystem is mounted exactly at mountpoint.
// It never touches the mount itself, so it does not hang on a dead server.
func IsMounted(mountpoint string) (bool, error) {
	mp, err := canonical(mountpoint)
	if err != nil {
		return false, err
	}
	n, err := syscall.Getfsstat(nil, mntNoWait)
	if err != nil {
		return false, fmt.Errorf("nfsfs: getfsstat: %w", err)
	}
	buf := make([]syscall.Statfs_t, n+8)
	n, err = syscall.Getfsstat(buf, mntNoWait)
	if err != nil {
		return false, fmt.Errorf("nfsfs: getfsstat: %w", err)
	}
	for _, st := range buf[:n] {
		if cstr(st.Mntonname[:]) == mp {
			return true, nil
		}
	}
	return false, nil
}

// canonical returns the absolute, symlink-free form of mountpoint as the kernel
// records it (/tmp -> /private/tmp), without stat'ing the mount point itself.
func canonical(mountpoint string) (string, error) {
	abs, err := filepath.Abs(mountpoint)
	if err != nil {
		return "", err
	}
	dir, base := filepath.Split(abs)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Join(dir, base), nil
}

func cstr(b []int8) string {
	s := make([]byte, 0, len(b))
	for _, c := range b {
		if c == 0 {
			break
		}
		s = append(s, byte(c))
	}
	return string(s)
}

// From <sys/mount.h>; not exported by package syscall.
const (
	mntForce  = 0x00080000 // MNT_FORCE
	mntNoWait = 2          // MNT_NOWAIT
)
