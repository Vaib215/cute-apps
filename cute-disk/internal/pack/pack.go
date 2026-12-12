// Package pack defines the two blob formats Cute Disk uploads:
//
//  1. Packs: many sealed chunks concatenated, plus a sealed footer listing them, so the
//     index could be rebuilt from packs alone. Layout:
//     "CDPK0001" | sealed chunk | sealed chunk | ... | sealed footer | u32 footerLen (LE) | "CDPKEND1"
//     The index stores each chunk's (pack ref, offset, length) and fetches just that range.
//
//  2. Index snapshots: the SQLite index, zstd-compressed and sealed, prefixed with the
//     password-wrapped master key so restore needs only the password. Layout:
//     "CDSN0001" | u32 wrappedLen (LE) | wrapped master | sealed(zstd(sqlite bytes))
//
// SIGNATURES IN THIS FILE ARE A CONTRACT used by other packages. Do not change them.
package pack

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
	"github.com/klauspost/compress/zstd"
)

// TargetSize is when the uploader seals a pack and starts a new one.
const TargetSize = 64 << 20

// Entry locates one sealed chunk inside a pack.
type Entry struct {
	ID  crypt.ID
	Off int64 // byte offset of the sealed chunk within the pack blob
	Len int64 // sealed length (plaintext len + crypt.Overhead)
}

// Builder accumulates sealed chunks in memory. Not safe for concurrent use.
type Builder struct {
	keys    *crypt.Keys
	buf     []byte
	entries []Entry
}

const (
	packMagic    = "CDPK0001"
	packEndMagic = "CDPKEND1"
	snapMagic    = "CDSN0001"

	footerAD   = "cutedisk pack footer v1"
	snapshotAD = "cutedisk snapshot v1"

	// footer plaintext: repeated entries of ID(32) | off u64 LE | len u64 LE
	entrySize  = 32 + 8 + 8
	trailerLen = 4 + len(packEndMagic)

	// maxSnapshotSize bounds decompressed snapshot size (defence in depth; the
	// payload is authenticated before it is decompressed).
	maxSnapshotSize = 16 << 30
)

// ErrCorrupt is wrapped by errors for malformed or truncated blobs (authentication
// failures come from crypt instead).
var ErrCorrupt = errors.New("pack: corrupt or truncated blob")

func NewBuilder(k *crypt.Keys) *Builder {
	b := &Builder{keys: k, buf: make([]byte, 0, 1<<20)}
	b.buf = append(b.buf, packMagic...)
	return b
}

// Add appends an already-sealed chunk and returns where it will live.
func (b *Builder) Add(id crypt.ID, sealed []byte) Entry {
	e := Entry{ID: id, Off: int64(len(b.buf)), Len: int64(len(sealed))}
	b.buf = append(b.buf, sealed...)
	b.entries = append(b.entries, e)
	return e
}

// Size is the current byte size (header + chunks, footer excluded).
func (b *Builder) Size() int64 { return int64(len(b.buf)) }

// Len is the number of chunks added.
func (b *Builder) Len() int { return len(b.entries) }

// Finish appends the footer and returns the complete blob and its entries.
// The Builder must not be used afterwards.
func (b *Builder) Finish() ([]byte, []Entry) {
	table := make([]byte, 0, len(b.entries)*entrySize)
	for _, e := range b.entries {
		table = append(table, e.ID[:]...)
		table = binary.LittleEndian.AppendUint64(table, uint64(e.Off))
		table = binary.LittleEndian.AppendUint64(table, uint64(e.Len))
	}
	footer := b.keys.Seal(table, []byte(footerAD))
	blob := append(b.buf, footer...)
	blob = binary.LittleEndian.AppendUint32(blob, uint32(len(footer)))
	blob = append(blob, packEndMagic...)
	entries := b.entries
	b.buf, b.entries, b.keys = nil, nil, nil
	return blob, entries
}

// ParseFooter reads the entry table from a complete pack blob (recovery path).
func ParseFooter(k *crypt.Keys, blob []byte) ([]Entry, error) {
	n := len(blob)
	if n < len(packMagic)+crypt.Overhead+trailerLen {
		return nil, fmt.Errorf("%w: pack is %d bytes", ErrCorrupt, n)
	}
	if string(blob[:len(packMagic)]) != packMagic {
		return nil, fmt.Errorf("%w: bad pack magic", ErrCorrupt)
	}
	if string(blob[n-len(packEndMagic):]) != packEndMagic {
		return nil, fmt.Errorf("%w: bad pack end magic", ErrCorrupt)
	}
	footerLen := int64(binary.LittleEndian.Uint32(blob[n-trailerLen:]))
	footerStart := int64(n-trailerLen) - footerLen
	if footerLen < crypt.Overhead || footerStart < int64(len(packMagic)) {
		return nil, fmt.Errorf("%w: bad footer length %d", ErrCorrupt, footerLen)
	}
	table, err := k.Open(blob[footerStart:footerStart+footerLen], []byte(footerAD))
	if err != nil {
		return nil, fmt.Errorf("pack: footer: %w", err)
	}
	if len(table)%entrySize != 0 {
		return nil, fmt.Errorf("%w: footer table length %d", ErrCorrupt, len(table))
	}
	entries := make([]Entry, 0, len(table)/entrySize)
	for p := table; len(p) > 0; p = p[entrySize:] {
		var e Entry
		copy(e.ID[:], p[:32])
		off := binary.LittleEndian.Uint64(p[32:])
		ln := binary.LittleEndian.Uint64(p[40:])
		if off < uint64(len(packMagic)) || ln < crypt.Overhead || off > uint64(footerStart) || ln > uint64(footerStart)-off {
			return nil, fmt.Errorf("%w: entry out of range (off %d len %d)", ErrCorrupt, off, ln)
		}
		e.Off, e.Len = int64(off), int64(ln)
		entries = append(entries, e)
	}
	return entries, nil
}

var (
	zOnce sync.Once
	zEnc  *zstd.Encoder
	zDec  *zstd.Decoder
	zErr  error
)

// codecs returns shared zstd coders; EncodeAll/DecodeAll are safe for concurrent use.
func codecs() (*zstd.Encoder, *zstd.Decoder, error) {
	zOnce.Do(func() {
		zEnc, zErr = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if zErr != nil {
			return
		}
		zDec, zErr = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxSnapshotSize))
	})
	return zEnc, zDec, zErr
}

// EncodeSnapshot builds an index snapshot blob.
func EncodeSnapshot(k *crypt.Keys, wrappedMaster, sqlite []byte) ([]byte, error) {
	if uint64(len(wrappedMaster)) > 1<<32-1 {
		return nil, errors.New("pack: wrapped master too large")
	}
	enc, _, err := codecs()
	if err != nil {
		return nil, fmt.Errorf("pack: zstd: %w", err)
	}
	sealed := k.Seal(enc.EncodeAll(sqlite, nil), []byte(snapshotAD))
	out := make([]byte, 0, len(snapMagic)+4+len(wrappedMaster)+len(sealed))
	out = append(out, snapMagic...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(wrappedMaster)))
	out = append(out, wrappedMaster...)
	out = append(out, sealed...)
	return out, nil
}

// splitSnapshot returns (wrapped master, sealed payload).
func splitSnapshot(blob []byte) ([]byte, []byte, error) {
	hdr := len(snapMagic) + 4
	if len(blob) < hdr {
		return nil, nil, fmt.Errorf("%w: snapshot is %d bytes", ErrCorrupt, len(blob))
	}
	if string(blob[:len(snapMagic)]) != snapMagic {
		return nil, nil, fmt.Errorf("%w: bad snapshot magic", ErrCorrupt)
	}
	wl := uint64(binary.LittleEndian.Uint32(blob[len(snapMagic):]))
	if wl > uint64(len(blob)-hdr) || uint64(len(blob)-hdr)-wl < crypt.Overhead {
		return nil, nil, fmt.Errorf("%w: bad wrapped key length %d", ErrCorrupt, wl)
	}
	end := hdr + int(wl)
	return blob[hdr:end:end], blob[end:], nil
}

// SnapshotWrappedMaster extracts the wrapped master key (first step of restore).
func SnapshotWrappedMaster(blob []byte) ([]byte, error) {
	w, _, err := splitSnapshot(blob)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), w...), nil
}

// DecodeSnapshot returns the SQLite bytes; k must come from the unwrapped master.
func DecodeSnapshot(k *crypt.Keys, blob []byte) ([]byte, error) {
	_, sealed, err := splitSnapshot(blob)
	if err != nil {
		return nil, err
	}
	z, err := k.Open(sealed, []byte(snapshotAD))
	if err != nil {
		return nil, fmt.Errorf("pack: snapshot: %w", err)
	}
	_, dec, err := codecs()
	if err != nil {
		return nil, fmt.Errorf("pack: zstd: %w", err)
	}
	out, err := dec.DecodeAll(z, nil)
	if err != nil {
		return nil, fmt.Errorf("pack: snapshot decompress: %w", err)
	}
	return out, nil
}
