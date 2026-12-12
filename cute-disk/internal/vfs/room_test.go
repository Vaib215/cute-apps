package vfs

import (
	"bytes"
	"errors"
	"math/rand"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// Over MaxDirty, a writer waits for the background uploader and then succeeds.
func TestBackpressureWaitsForUploads(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.MaxDirty = 8 << 20 // two 4 MiB blocks
		c.FlushIdle = 50 * time.Millisecond
		c.PackIdle = 50 * time.Millisecond
	})
	e.rem.Latency = 200 * time.Millisecond
	ino := e.mustCreate(fsapi.RootIno, "big")
	data := make([]byte, 24<<20)
	rand.New(rand.NewSource(1)).Read(data)

	var sawThrottle atomic.Bool
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
				if e.fs.Status().Throttled {
					sawThrottle.Store(true)
				}
			}
		}
	}()
	for off := 0; off < len(data); off += 1 << 20 {
		if _, err := e.fs.WriteAt(ino, data[off:off+1<<20], int64(off)); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
		if d := e.fs.dirtyBytes(); d > 8<<20+4<<20 {
			t.Fatalf("dirty data %d exceeded limit by more than one block", d)
		}
	}
	close(done)
	if !sawThrottle.Load() {
		t.Error("writer was never throttled")
	}
	e.sync()
	if got := e.readAll(ino); !bytes.Equal(got, data) {
		t.Fatal("content mismatch after throttled write")
	}
}

// When uploads can't progress (paused/offline), a writer over the limit fails fast.
func TestBackpressureFailsWhenUploadsBlocked(t *testing.T) {
	var can atomic.Bool
	e := newEnv(t, func(c *Config) {
		c.MaxDirty = 4 << 20
		c.CanUpload = can.Load
	})
	ino := e.mustCreate(fsapi.RootIno, "f")
	buf := make([]byte, 4<<20)
	e.mustWrite(ino, buf, 0) // reaches the limit
	start := time.Now()
	_, err := e.fs.WriteAt(ino, buf, 4<<20)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("want ENOSPC, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("blocked writer should fail fast when uploads can't progress")
	}
	can.Store(true)
	e.sync()
	e.mustWrite(ino, buf, 4<<20) // room again after upload
}
