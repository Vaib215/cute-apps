package vfs

import (
	"sync/atomic"
	"syscall"
	"time"
)

// Backpressure. Writes land in local staging and upload in the background, so a big
// copy can outrun the network and fill the SSD (which is also the system disk). When
// not-yet-uploaded data reaches Config.MaxDirty, or free space on the staging volume
// drops below Config.MinFree, WriteAt waits for uploads to catch up instead of failing,
// which slows the copy down to upload speed. It fails with ENOSPC only when waiting
// can't help: nothing left to upload, uploads impossible right now (CanUpload false:
// paused or offline), or no progress within roomMaxWait.

const (
	roomPoll    = 250 * time.Millisecond
	roomMaxWait = 10 * time.Minute
)

var errNoSpace = errno(syscall.ENOSPC)

// throttledFlag is read by Status.
type throttledFlag struct{ n atomic.Int32 }

func (f *FS) dirtyBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for b := range f.dirty {
		n += b.dlen
	}
	return n
}

func diskFree(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1 // unknown: don't throttle on it
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func (f *FS) overLimit() (over bool, dirty int64) {
	dirty = f.dirtyBytes()
	if f.cfg.MaxDirty > 0 && dirty >= f.cfg.MaxDirty {
		return true, dirty
	}
	if f.cfg.MinFree > 0 {
		if free := diskFree(f.stagingDir); free >= 0 && free < f.cfg.MinFree {
			return true, dirty
		}
	}
	return false, dirty
}

// waitForRoom blocks a writer while staging is over its limits (see above).
func (f *FS) waitForRoom() error {
	if f.cfg.MaxDirty <= 0 && f.cfg.MinFree <= 0 {
		return nil
	}
	over, dirty := f.overLimit()
	if !over {
		return nil
	}
	f.throttled.n.Add(1)
	defer f.throttled.n.Add(-1)
	deadline := time.Now().Add(roomMaxWait)
	for {
		if dirty == 0 || (f.cfg.CanUpload != nil && !f.cfg.CanUpload()) || time.Now().After(deadline) {
			return errNoSpace
		}
		select {
		case <-f.ctx.Done():
			return errNoSpace
		case <-time.After(roomPoll):
		}
		before := dirty
		if over, dirty = f.overLimit(); !over {
			return nil
		}
		if dirty < before { // uploads are making progress: keep waiting
			deadline = time.Now().Add(roomMaxWait)
		}
	}
}
