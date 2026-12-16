package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

var (
	errOffline = errors.New("offline: Telegram is not reachable yet")
	errPaused  = errors.New("uploads are paused")
)

// liveRemote wraps the Telegram client so the disk can mount before Telegram is
// reachable (cached and dirty data still work), uploads can be paused, and transfer
// rates can be shown in the menu bar.
type liveRemote struct {
	mu     sync.Mutex
	inner  remote.Remote
	ready  chan struct{}
	paused bool
	resume chan struct{} // closed on resume

	up, down   rateMeter
	inflight   atomic.Int64 // bytes already sent of Puts still in progress
	lastNetErr atomic.Int64 // unix nanos of the last network failure
}

func newLiveRemote() *liveRemote {
	return &liveRemote{ready: make(chan struct{}), resume: make(chan struct{})}
}

func (l *liveRemote) setInner(r remote.Remote) {
	l.mu.Lock()
	l.inner = r
	l.mu.Unlock()
	close(l.ready)
}

func (l *liveRemote) connected() bool {
	select {
	case <-l.ready:
		return true
	default:
		return false
	}
}

// get waits for the connection up to wait (0 = until ctx ends).
func (l *liveRemote) get(ctx context.Context, wait time.Duration) (remote.Remote, error) {
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	select {
	case <-l.ready:
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.inner, nil
	case <-ctx.Done():
		return nil, errOffline
	}
}

func (l *liveRemote) setPaused(p bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if p == l.paused {
		return
	}
	l.paused = p
	if p {
		l.resume = make(chan struct{})
	} else {
		close(l.resume)
	}
}

func (l *liveRemote) isPaused() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.paused
}

// waitUnpaused blocks uploads while paused.
func (l *liveRemote) waitUnpaused(ctx context.Context) error {
	l.mu.Lock()
	p, ch := l.paused, l.resume
	l.mu.Unlock()
	if !p {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *liveRemote) noteErr(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, remote.ErrNotFound) {
		l.lastNetErr.Store(time.Now().UnixNano())
	}
	return err
}

func (l *liveRemote) recentNetErr() bool {
	t := l.lastNetErr.Load()
	return t != 0 && time.Since(time.Unix(0, t)) < 60*time.Second
}

type countingReader struct {
	r        io.Reader
	m        *rateMeter
	inflight *atomic.Int64
	sent     *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.m.add(n)
	if n > 0 {
		c.inflight.Add(int64(n))
		c.sent.Add(int64(n))
	}
	return n, err
}

func (l *liveRemote) Put(ctx context.Context, name string, r io.Reader, size int64) (remote.Ref, error) {
	if err := l.waitUnpaused(ctx); err != nil {
		return "", err
	}
	in, err := l.get(ctx, 0)
	if err != nil {
		return "", err
	}
	var sent atomic.Int64
	defer func() { l.inflight.Add(-sent.Load()) }()
	ref, err := in.Put(ctx, name, countingReader{r, &l.up, &l.inflight, &sent}, size)
	return ref, l.noteErr(err)
}

func (l *liveRemote) Get(ctx context.Context, ref remote.Ref, off, length int64) ([]byte, error) {
	// Reads come from Finder/apps through a hard NFS mount: fail fast when offline
	// instead of hanging the app.
	in, err := l.get(ctx, 15*time.Second)
	if err != nil {
		return nil, err
	}
	b, err := in.Get(ctx, ref, off, length)
	l.down.add(len(b))
	return b, l.noteErr(err)
}

func (l *liveRemote) Delete(ctx context.Context, refs []remote.Ref) error {
	in, err := l.get(ctx, 0)
	if err != nil {
		return err
	}
	return l.noteErr(in.Delete(ctx, refs))
}

func (l *liveRemote) SetPinned(ctx context.Context, ref remote.Ref) error {
	if err := l.waitUnpaused(ctx); err != nil {
		return err
	}
	in, err := l.get(ctx, 0)
	if err != nil {
		return err
	}
	return l.noteErr(in.SetPinned(ctx, ref))
}

func (l *liveRemote) Pinned(ctx context.Context) (remote.Ref, error) {
	in, err := l.get(ctx, 0)
	if err != nil {
		return "", err
	}
	ref, err := in.Pinned(ctx)
	return ref, l.noteErr(err)
}

// rateMeter is a smoothed bytes/second counter over 1-second buckets (~10 s window).
type rateMeter struct {
	total   atomic.Int64 // all bytes ever counted
	mu      sync.Mutex
	buckets [10]int64
	stamp   [10]int64 // unix second of each bucket
}

func (m *rateMeter) add(n int) {
	if n <= 0 {
		return
	}
	m.total.Add(int64(n))
	now := time.Now().Unix()
	i := now % 10
	m.mu.Lock()
	if m.stamp[i] != now {
		m.stamp[i], m.buckets[i] = now, 0
	}
	m.buckets[i] += int64(n)
	m.mu.Unlock()
}

func (m *rateMeter) rate() int64 {
	now := time.Now().Unix()
	var sum int64
	m.mu.Lock()
	for i := range m.buckets {
		if now-m.stamp[i] < 10 {
			sum += m.buckets[i]
		}
	}
	m.mu.Unlock()
	return sum / 10
}
