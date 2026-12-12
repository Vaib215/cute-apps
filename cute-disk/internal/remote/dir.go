package remote

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Dir is a Remote backed by a local directory, for tests and offline development.
// Latency, if set, is slept on every call to mimic a slow network.
type Dir struct {
	Root    string
	Latency time.Duration

	mu   sync.Mutex
	next int64
}

func NewDir(root string) (*Dir, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	d := &Dir{Root: root}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if n, err := strconv.ParseInt(e.Name(), 10, 64); err == nil && n > d.next {
			d.next = n
		}
	}
	return d, nil
}

func (d *Dir) wait(ctx context.Context) error {
	if d.Latency == 0 {
		return ctx.Err()
	}
	select {
	case <-time.After(d.Latency):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Dir) Put(ctx context.Context, name string, r io.Reader, size int64) (Ref, error) {
	if err := d.wait(ctx); err != nil {
		return "", err
	}
	d.mu.Lock()
	d.next++
	id := d.next
	d.mu.Unlock()
	p := filepath.Join(d.Root, strconv.FormatInt(id, 10))
	f, err := os.Create(p + ".tmp")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("remote.Dir: put %s: got %d bytes, want %d", name, n, size)
	}
	if err != nil {
		os.Remove(p + ".tmp")
		return "", err
	}
	return Ref(strconv.FormatInt(id, 10)), os.Rename(p+".tmp", p)
}

func (d *Dir) Get(ctx context.Context, ref Ref, off, length int64) ([]byte, error) {
	if err := d.wait(ctx); err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(d.Root, string(ref)))
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, off); err != nil {
		return nil, fmt.Errorf("remote.Dir: get %s [%d+%d]: %w", ref, off, length, err)
	}
	return buf, nil
}

func (d *Dir) Delete(ctx context.Context, refs []Ref) error {
	for _, r := range refs {
		if err := os.Remove(filepath.Join(d.Root, string(r))); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (d *Dir) SetPinned(ctx context.Context, ref Ref) error {
	p := filepath.Join(d.Root, "pinned")
	if err := os.WriteFile(p+".tmp", []byte(ref), 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (d *Dir) Pinned(ctx context.Context) (Ref, error) {
	b, err := os.ReadFile(filepath.Join(d.Root, "pinned"))
	if os.IsNotExist(err) {
		return "", ErrNotFound
	}
	return Ref(b), err
}
