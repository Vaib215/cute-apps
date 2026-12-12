package vfs

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/Vaib215/cute-apps/cute-disk/internal/pack"
	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

// How restore learns the snapshot's size
//
// Remote.Get needs an exact length, and Remote cannot report a blob's size. So
// each snapshot is uploaded as two blobs: the snapshot itself, then a fixed-size
// (pointerSize bytes) plaintext "pointer" blob holding the snapshot's ref and
// length. The pointer is what gets pinned. Restore reads the pinned pointer (whose
// size is a constant), then the snapshot. The pointer holds no secrets; tampering
// with it only makes decryption of the snapshot fail.
//
//	"CDPT0001" | u64 snapshot size (LE) | u16 ref length (LE) | ref bytes | zero padding
const (
	pointerMagic = "CDPT0001"
	pointerSize  = 256
)

func encodePointer(ref remote.Ref, size int64) ([]byte, error) {
	if len(ref) > pointerSize-18 {
		return nil, fmt.Errorf("vfs: snapshot ref too long (%d bytes)", len(ref))
	}
	b := make([]byte, pointerSize)
	copy(b, pointerMagic)
	binary.LittleEndian.PutUint64(b[8:], uint64(size))
	binary.LittleEndian.PutUint16(b[16:], uint16(len(ref)))
	copy(b[18:], ref)
	return b, nil
}

func decodePointer(b []byte) (remote.Ref, int64, error) {
	if len(b) != pointerSize || string(b[:8]) != pointerMagic {
		return "", 0, errors.New("vfs: pinned blob is not a snapshot pointer")
	}
	size := int64(binary.LittleEndian.Uint64(b[8:]))
	n := int(binary.LittleEndian.Uint16(b[16:]))
	if n == 0 || 18+n > pointerSize || size <= 0 || size > 1<<40 {
		return "", 0, errors.New("vfs: corrupt snapshot pointer")
	}
	return remote.Ref(b[18 : 18+n]), size, nil
}

// snapshot uploads the index if it changed since the last snapshot (or if there
// is none yet), pins it, and then deletes the previous snapshot and the packs
// that were unreferenced before this snapshot was taken. Runs on the uploader
// goroutine.
func (f *FS) snapshot(ctx context.Context) error {
	f.mu.Lock()
	if f.changeSeq == f.snapSeq && f.snapRef != "" {
		f.mu.Unlock()
		return nil
	}
	if err := f.flushMetaLocked(); err != nil {
		f.mu.Unlock()
		return err
	}
	epoch := f.snapEpoch
	w := f.begin()
	w.do(f.st.setMeta, "snap_epoch", strconv.FormatInt(epoch+1, 10))
	if err := w.commit(); err != nil {
		f.mu.Unlock()
		return eio(err)
	}
	f.snapEpoch = epoch + 1
	seq := f.changeSeq
	f.mu.Unlock()

	// VACUUM INTO on a separate connection reads a consistent committed state
	// without blocking writers.
	tmp := filepath.Join(f.dataDir, "snapshot.tmp")
	os.Remove(tmp)
	if _, err := f.rdb.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vfs: vacuum into: %w", err)
	}
	raw, err := os.ReadFile(tmp)
	os.Remove(tmp)
	if err != nil {
		return fmt.Errorf("vfs: read snapshot: %w", err)
	}
	blob, err := pack.EncodeSnapshot(f.keys, f.cfg.WrappedMaster, raw)
	if err != nil {
		return fmt.Errorf("vfs: encode snapshot: %w", err)
	}
	ref, err := f.putRetry(ctx, "index", blob)
	if err != nil {
		return err
	}
	ptr, err := encodePointer(ref, int64(len(blob)))
	if err != nil {
		return err
	}
	pref, err := f.putRetry(ctx, "index-pointer", ptr)
	if err != nil {
		return err
	}
	if err := f.retry(ctx, "pin snapshot", func() error { return f.rem.SetPinned(ctx, pref) }); err != nil {
		return err
	}

	f.mu.Lock()
	oldRef, oldPtr := f.snapRef, f.snapPtr
	w = f.begin()
	w.do(f.st.setMeta, "snap_ref", string(ref))
	w.do(f.st.setMeta, "snap_ptr", string(pref))
	if err := w.commit(); err != nil {
		f.log.Error("vfs: record snapshot ref", "err", err)
	}
	f.snapRef, f.snapPtr = ref, pref
	f.snapSeq = seq
	f.lastSnap = time.Now()
	f.lastErr = ""
	var dels []remote.Ref
	for _, pd := range f.pendingDel {
		if pd.epoch <= epoch {
			dels = append(dels, pd.ref)
		}
	}
	if oldRef != "" {
		dels = append(dels, oldRef)
	}
	if oldPtr != "" {
		dels = append(dels, oldPtr)
	}
	f.mu.Unlock()

	if len(dels) == 0 {
		return nil
	}
	if err := f.rem.Delete(ctx, dels); err != nil {
		f.log.Warn("vfs: delete old blobs (will retry after next snapshot)", "err", err)
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.pendingDel[:0]
	for _, pd := range f.pendingDel {
		if pd.epoch > epoch {
			kept = append(kept, pd)
		}
	}
	f.pendingDel = kept
	w = f.begin()
	w.do(f.st.delPendingTo, epoch)
	if err := w.commit(); err != nil {
		f.log.Warn("vfs: clear pending deletes", "err", err)
	}
	return nil
}

// Restore downloads the pinned index snapshot from r, decrypts it with password
// and writes it as dataDir/index.sqlite, returning the master key (so the caller
// can store it in the Keychain and derive Keys for Open). dataDir must not already
// contain an index or staged data.
func Restore(ctx context.Context, r remote.Remote, password string, dataDir string) ([]byte, error) {
	idx := filepath.Join(dataDir, "index.sqlite")
	if _, err := os.Stat(idx); err == nil {
		return nil, fmt.Errorf("vfs: restore: %s already exists", idx)
	}
	if ents, err := os.ReadDir(filepath.Join(dataDir, "staging")); err == nil && len(ents) > 0 {
		return nil, errors.New("vfs: restore: data dir has staged (unuploaded) data")
	}
	pref, err := r.Pinned(ctx)
	if err != nil {
		return nil, fmt.Errorf("vfs: restore: find snapshot: %w", err)
	}
	ptr, err := r.Get(ctx, pref, 0, pointerSize)
	if err != nil {
		return nil, fmt.Errorf("vfs: restore: read snapshot pointer: %w", err)
	}
	ref, size, err := decodePointer(ptr)
	if err != nil {
		return nil, err
	}
	blob, err := r.Get(ctx, ref, 0, size)
	if err != nil {
		return nil, fmt.Errorf("vfs: restore: read snapshot: %w", err)
	}
	wrapped, err := pack.SnapshotWrappedMaster(blob)
	if err != nil {
		return nil, fmt.Errorf("vfs: restore: %w", err)
	}
	master, err := crypt.UnwrapMaster(wrapped, password)
	if err != nil {
		return nil, err
	}
	keys, err := crypt.FromMaster(master)
	if err != nil {
		return nil, err
	}
	raw, err := pack.DecodeSnapshot(keys, blob)
	if err != nil {
		return nil, fmt.Errorf("vfs: restore: decode snapshot: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	tmp := idx + ".restore"
	os.Remove(tmp)
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return nil, err
	}
	// Point the restored index at the snapshot we came from so the next snapshot
	// replaces (and deletes) it, and check it is a sane database.
	db, err := sql.Open("sqlite", dsn(tmp))
	if err == nil {
		var res string
		if err = db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&res); err == nil && res != "ok" {
			err = fmt.Errorf("integrity check: %s", res)
		}
		if err == nil {
			_, err = db.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES('snap_ref',?),('snap_ptr',?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(ref), string(pref))
		}
		if err == nil {
			_, err = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		}
		if cerr := db.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		removeDB(tmp)
		return nil, fmt.Errorf("vfs: restore: %w", err)
	}
	os.Remove(tmp + "-wal")
	os.Remove(tmp + "-shm")
	if err := os.Rename(tmp, idx); err != nil {
		removeDB(tmp)
		return nil, err
	}
	return master, nil
}

func removeDB(p string) {
	os.Remove(p)
	os.Remove(p + "-wal")
	os.Remove(p + "-shm")
}
