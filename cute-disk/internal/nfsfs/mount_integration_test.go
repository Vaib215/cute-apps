//go:build integration && darwin

// Real-mount test: serves memback, mounts it with mount_nfs (no sudo) and drives
// it with ordinary shell tools. Run with:
//
//	go test -tags integration -race -run Integration -v ./internal/nfsfs/
package nfsfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
	"github.com/Vaib215/cute-apps/cute-disk/internal/nfsfs/memback"
)

const testDiskID = 0xC0DE15C

func TestIntegrationMount(t *testing.T) {
	ctx := context.Background()
	back := memback.New()
	addr, stop, err := Serve(ctx, back, testDiskID)
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = stop()
		}
	}()

	base, err := os.MkdirTemp("", "nfsfs-it-")
	if err != nil {
		t.Fatal(err)
	}
	mnt := filepath.Join(base, "Cute Disk")
	src := filepath.Join(base, "src")
	if err := Mount(addr, mnt); err != nil {
		t.Fatal(err)
	}
	// Always unmount and clean up, even on failure.
	defer func() {
		if err := Unmount(mnt, true); err != nil {
			t.Errorf("unmount: %v", err)
		}
		if ok, _ := IsMounted(mnt); ok {
			t.Errorf("still mounted: %s", mnt)
		}
		if err := os.RemoveAll(base); err != nil {
			t.Errorf("cleanup: %v", err)
		}
		if out, _ := exec.Command("mount").Output(); bytes.Contains(out, []byte(base)) {
			t.Errorf("stray mount left:\n%s", out)
		}
	}()
	if ok, err := IsMounted(mnt); err != nil || !ok {
		t.Fatalf("IsMounted = %v, %v", ok, err)
	}
	if err := Mount(addr, mnt); err == nil {
		t.Fatal("double mount succeeded")
	}
	mountLine := grepMount(t, mnt)
	t.Logf("mount: %s", mountLine)

	sh := func(script string) string {
		t.Helper()
		cmd := exec.Command("/bin/bash", "-euo", "pipefail", "-c", script)
		cmd.Dir = mnt
		cmd.Env = append(os.Environ(), "M="+mnt, "S="+src)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		start := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatalf("script failed: %v\n--- script:\n%s\n--- output:\n%s", err, script, out.String())
		}
		t.Logf("ok (%v): %s", time.Since(start).Round(time.Millisecond), firstLine(script))
		return out.String()
	}

	// Local source material.
	if err := os.MkdirAll(filepath.Join(src, "tree", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 50<<20)
	rand.Read(big)
	if err := os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	for i, p := range []string{"tree/one.txt", "tree/a/two.txt", "tree/a/b/three.bin", "tree/a/b/.hidden", "tree/é-nfd-test.txt"} {
		data := bytes.Repeat([]byte{byte('a' + i)}, 1000*(i+1)+i)
		if err := os.WriteFile(filepath.Join(src, p), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a/two.txt", filepath.Join(src, "tree", "link")); err != nil {
		t.Fatal(err)
	}

	sh(`cp "$S/big.bin" "$M/" && cmp "$S/big.bin" "$M/big.bin"`)
	sh(`cp "$S/tree/one.txt" "$M/one.txt" && cmp "$S/tree/one.txt" one.txt`)
	sh(`cp -p "$S/tree/a/two.txt" "$M/two-p.txt" && cmp "$S/tree/a/two.txt" two-p.txt`)
	sh(`cp -R "$S/tree" "$M/cpR" && diff -r -x "._*" "$S/tree" "$M/cpR" && [ "$(readlink cpR/link)" = a/two.txt ]`)
	sh(`ditto "$S/tree" "$M/ditto" && diff -r -x "._*" "$S/tree" "$M/ditto"`)
	sh(`ditto "$S/big.bin" "$M/ditto-big.bin" && cmp "$S/big.bin" ditto-big.bin`)
	sh(`mkdir -p deep/x/y/z && [ -d deep/x/y/z ] && mkdir -p deep/x/y/z`)
	sh(`mv one.txt deep/x/moved.txt && [ ! -e one.txt ] && cmp "$S/tree/one.txt" deep/x/moved.txt`)
	sh(`mv ditto deep/x/y/ditto-moved && diff -r -x "._*" "$S/tree" deep/x/y/ditto-moved`)
	sh(`echo replaced > r1 && echo old > r2 && mv r1 r2 && [ "$(cat r2)" = replaced ] && [ ! -e r1 ]`)
	sh(`ln -s deep/x/moved.txt sl && [ "$(readlink sl)" = deep/x/moved.txt ] && cmp sl "$S/tree/one.txt" && ln -s /nowhere dangling && [ -L dangling ] && rm dangling`)
	sh(`printf 'line1\n' > app.txt && printf 'line2\n' >> app.txt && printf 'line3\n' >> app.txt && [ "$(cat app.txt)" = "$(printf 'line1\nline2\nline3')" ]`)
	sh(`cp "$S/big.bin" "$S/big-edit.bin"
        printf 'PATCHED' | dd of="$S/big-edit.bin" bs=1 seek=1000000 conv=notrunc 2>/dev/null
        printf 'PATCHED' | dd of="$M/big.bin" bs=1 seek=1000000 conv=notrunc 2>/dev/null
        cmp "$S/big-edit.bin" "$M/big.bin"`)
	sh(`touch -t 200001020304.05 two-p.txt && [ "$(stat -f %m two-p.txt)" = "$(date -j -f %Y%m%d%H%M.%S 200001020304.05 +%s)" ]`)
	sh(`chmod 600 two-p.txt && [ "$(stat -f %Lp two-p.txt)" = 600 ] && chmod 755 deep && [ "$(stat -f %Lp deep)" = 755 ]`)
	sh(`[ "$(stat -f %u two-p.txt)" = "$(id -u)" ]`)
	sh(`xattr -w com.cutedisk.test "hello tag" two-p.txt && [ "$(xattr -p com.cutedisk.test two-p.txt)" = "hello tag" ] && [ -f ._two-p.txt ]`)
	sh(`xattr -w com.apple.metadata:_kMDItemUserTags '("Red\n6")' app.txt && xattr -l app.txt | grep -q _kMDItemUserTags`)
	sh(`mv two-p.txt two-renamed.txt && [ "$(xattr -p com.cutedisk.test two-renamed.txt)" = "hello tag" ]`)
	sh(`: > empty && [ ! -s empty ] && dd if=/dev/null of=empty bs=1 seek=12345 2>/dev/null && [ "$(stat -f %z empty)" = 12345 ]`)
	ls := sh(`ls -la . deep/x`)
	if !strings.Contains(ls, "big.bin") || !strings.Contains(ls, "moved.txt") {
		t.Fatalf("ls missing entries:\n%s", ls)
	}
	sh(`[ "$(find cpR -type f ! -name '._*' | wc -l | tr -d ' ')" = 5 ] && find . -name 'three.bin' | grep -q three.bin`)
	sh(`du -sk . && du -sh cpR`)
	df := sh(`df -k "$M" && df -h "$M"`)
	if !strings.Contains(df, mnt) {
		t.Fatalf("df doesn't show the mount:\n%s", df)
	}
	sh(`rm -r cpR deep/x/y && [ ! -e cpR ] && [ ! -e deep/x/y ] && rm -rf deep`)
	sh(`mkdir nonempty && touch nonempty/f && ! rmdir nonempty 2>/dev/null && rm -r nonempty`)
	sh(`! cat nope 2>/dev/null && ! mkdir big.bin 2>/dev/null`)

	// Disk full: ENOSPC must reach the writer as ENOSPC, not EIO.
	back.SetCapacity(back.Used() + 1<<20)
	out := shFail(t, mnt, `head -c 5000000 /dev/zero > "$TMPDIR/five.bin"; ls -la full.bin 2>&1; cp "$TMPDIR/five.bin" full.bin; e=$?; ls -la full.bin; rm -f "$TMPDIR/five.bin"; exit $e`)
	if !strings.Contains(out, "No space left on device") {
		t.Fatalf("want ENOSPC, got: %s", out)
	}
	back.SetCapacity(0)
	sh(`rm -f full.bin && df -k . | tail -1`)

	// Lots of entries: READDIR paging + cookies.
	sh(`mkdir many && cd many && for i in $(seq 1 1500); do : > "f$i"; done && [ "$(ls | wc -l | tr -d ' ')" = 1500 ] && cd .. && rm -r many`)

	// ---- Restart the server on the same port while mounted.
	held, err := os.OpenFile(filepath.Join(mnt, "held.txt"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := held.Write([]byte("before-")); err != nil {
		t.Fatal(err)
	}
	if err := held.Sync(); err != nil {
		t.Fatal(err)
	}
	dirFD, err := os.Open(filepath.Join(mnt, "ditto-big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer dirFD.Close()

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	stopped = true
	time.Sleep(500 * time.Millisecond)
	_, stop2, err := ServePort(ctx, back, testDiskID, addr.Port)
	if err != nil {
		t.Fatalf("restart on port %d: %v", addr.Port, err)
	}
	stop = stop2
	stopped = false

	// The open file's handle (inode-based) must still work: write through it.
	if _, err := held.Write([]byte("after")); err != nil {
		t.Fatalf("write via pre-restart handle: %v", err)
	}
	if err := held.Sync(); err != nil {
		t.Fatalf("fsync via pre-restart handle: %v", err)
	}
	a, err := back.Lookup(fsapi.RootIno, "held.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, a.Size)
	back.ReadAt(a.Ino, got, 0)
	if string(got) != "before-after" {
		t.Fatalf("backend has %q after restart", got)
	}
	// Reading at an offset the client hasn't cached goes to the new server.
	buf := make([]byte, 16)
	if _, err := dirFD.ReadAt(buf, 40<<20); err != nil {
		t.Fatalf("read via pre-restart handle: %v", err)
	}
	if !bytes.Equal(buf, big[40<<20:40<<20+16]) {
		t.Fatal("wrong data after restart")
	}
	sh(`ls -la >/dev/null && cmp "$S/big-edit.bin" big.bin && echo more >> app.txt && tail -1 app.txt | grep -q more`)

	// Everything left looks right from the backend side too.
	if _, err := back.Lookup(fsapi.RootIno, "big.bin"); err != nil {
		t.Fatal(err)
	}
	held.Close()
	dirFD.Close()
	if err := Unmount(mnt, false); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	if ok, _ := IsMounted(mnt); ok {
		t.Fatal("still mounted after Unmount")
	}
	if err := Unmount(mnt, false); err != nil {
		t.Fatalf("second unmount should be a no-op: %v", err)
	}
}

// shFail runs a script that must fail and returns its output.
func shFail(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("script unexpectedly succeeded: %s", script)
	}
	t.Logf("failed as expected: %s: %s", script, strings.TrimSpace(string(out)))
	return string(out)
}

func grepMount(t *testing.T, mnt string) string {
	t.Helper()
	out, err := exec.Command("mount").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, mnt) {
			return l
		}
	}
	t.Fatalf("%s not in mount output", mnt)
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}
