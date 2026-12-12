package pack

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/Vaib215/cute-apps/cute-disk/internal/crypt"
)

func keys(t testing.TB) *crypt.Keys {
	t.Helper()
	m, err := crypt.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := crypt.FromMaster(m)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func buildPack(t *testing.T, k *crypt.Keys, sizes []int) ([]byte, []Entry, [][]byte) {
	t.Helper()
	b := NewBuilder(k)
	if b.Size() != 8 || b.Len() != 0 {
		t.Fatalf("fresh builder size %d len %d", b.Size(), b.Len())
	}
	var plains [][]byte
	var added []Entry
	for i, n := range sizes {
		p := make([]byte, n)
		rand.Read(p)
		plains = append(plains, p)
		before := b.Size()
		e := b.Add(k.ChunkID(p), k.Seal(p, nil))
		if e.Off != before || e.Len != int64(n+crypt.Overhead) || b.Size() != before+e.Len || b.Len() != i+1 {
			t.Fatalf("entry %d: %+v (size before %d)", i, e, before)
		}
		added = append(added, e)
	}
	blob, entries := b.Finish()
	if len(entries) != len(added) {
		t.Fatalf("finish returned %d entries", len(entries))
	}
	for i := range added {
		if entries[i] != added[i] {
			t.Fatalf("entry %d changed: %+v vs %+v", i, entries[i], added[i])
		}
	}
	return blob, entries, plains
}

func TestPackRoundTrip(t *testing.T) {
	k := keys(t)
	blob, entries, plains := buildPack(t, k, []int{0, 1, 4096, 1 << 20, 333})
	if string(blob[:8]) != "CDPK0001" || string(blob[len(blob)-8:]) != "CDPKEND1" {
		t.Fatal("bad magics")
	}
	for i, e := range entries {
		got, err := k.Open(blob[e.Off:e.Off+e.Len], nil)
		if err != nil || !bytes.Equal(got, plains[i]) {
			t.Fatalf("chunk %d: %v", i, err)
		}
		if k.ChunkID(got) != e.ID {
			t.Fatalf("chunk %d id mismatch", i)
		}
	}
	parsed, err := ParseFooter(k, blob)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != len(entries) {
		t.Fatalf("parsed %d entries", len(parsed))
	}
	for i := range parsed {
		if parsed[i] != entries[i] {
			t.Fatalf("parsed %d: %+v vs %+v", i, parsed[i], entries[i])
		}
	}
}

func TestEmptyPack(t *testing.T) {
	k := keys(t)
	blob, entries, _ := buildPack(t, k, nil)
	if len(entries) != 0 {
		t.Fatal("entries")
	}
	parsed, err := ParseFooter(k, blob)
	if err != nil || len(parsed) != 0 {
		t.Fatalf("empty pack: %v %d", err, len(parsed))
	}
}

func TestParseFooterTamperAndTruncate(t *testing.T) {
	k := keys(t)
	blob, entries, _ := buildPack(t, k, []int{10, 20})
	footerStart := entries[len(entries)-1].Off + entries[len(entries)-1].Len
	// every byte of header, footer and trailer must matter
	for i := 0; i < len(blob); i++ {
		if i >= 8 && int64(i) < footerStart {
			continue // chunk bytes aren't covered by the footer
		}
		c := bytes.Clone(blob)
		c[i] ^= 0x01
		if _, err := ParseFooter(k, c); err == nil {
			t.Fatalf("tamper at %d accepted", i)
		}
	}
	for n := 0; n < len(blob); n++ {
		if _, err := ParseFooter(k, blob[:n]); err == nil {
			t.Fatalf("truncated to %d accepted", n)
		}
	}
	if _, err := ParseFooter(keys(t), blob); err == nil {
		t.Fatal("wrong key accepted")
	}
	// footer length pointing past the start must not panic
	c := bytes.Clone(blob)
	c[len(c)-12], c[len(c)-11], c[len(c)-10], c[len(c)-9] = 0xff, 0xff, 0xff, 0xff
	if _, err := ParseFooter(k, c); err == nil {
		t.Fatal("huge footer length accepted")
	}
	// chunk tamper is caught by Open on the chunk itself
	c = bytes.Clone(blob)
	c[entries[0].Off+15] ^= 1
	if _, err := k.Open(c[entries[0].Off:entries[0].Off+entries[0].Len], nil); err == nil {
		t.Fatal("chunk tamper not detected")
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	m, _ := crypt.NewMasterKey()
	k, _ := crypt.FromMaster(m)
	wrapped := bytes.Repeat([]byte{0xAB}, 82) // opaque to pack
	for _, db := range [][]byte{nil, []byte("SQLite format 3\x00"), bytes.Repeat([]byte("page "), 300000)} {
		blob, err := EncodeSnapshot(k, wrapped, db)
		if err != nil {
			t.Fatal(err)
		}
		if string(blob[:8]) != "CDSN0001" {
			t.Fatal("magic")
		}
		w, err := SnapshotWrappedMaster(blob)
		if err != nil || !bytes.Equal(w, wrapped) {
			t.Fatalf("wrapped: %v", err)
		}
		got, err := DecodeSnapshot(k, blob)
		if err != nil || !bytes.Equal(got, db) {
			t.Fatalf("decode: %v (len %d vs %d)", err, len(got), len(db))
		}
	}
}

func TestSnapshotWithRealWrap(t *testing.T) {
	if testing.Short() {
		t.Skip("argon2")
	}
	m, _ := crypt.NewMasterKey()
	k, _ := crypt.FromMaster(m)
	w, err := crypt.WrapMaster(m, "pw")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := EncodeSnapshot(k, w, []byte("db"))
	if err != nil {
		t.Fatal(err)
	}
	w2, _ := SnapshotWrappedMaster(blob)
	m2, err := crypt.UnwrapMaster(w2, "pw")
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := crypt.FromMaster(m2)
	if got, err := DecodeSnapshot(k2, blob); err != nil || string(got) != "db" {
		t.Fatalf("restore: %v", err)
	}
}

func TestSnapshotTamperAndTruncate(t *testing.T) {
	k := keys(t)
	wrapped := []byte("wrapped-master-key")
	blob, err := EncodeSnapshot(k, wrapped, bytes.Repeat([]byte("x"), 5000))
	if err != nil {
		t.Fatal(err)
	}
	wrapEnd := 12 + len(wrapped)
	for i := range blob {
		if i >= 12 && i < wrapEnd {
			continue // wrapped master bytes are authenticated by crypt.UnwrapMaster
		}
		c := bytes.Clone(blob)
		c[i] ^= 0x01
		if _, err := DecodeSnapshot(k, c); err == nil {
			t.Fatalf("tamper at %d accepted", i)
		}
	}
	for n := 0; n < len(blob); n++ {
		if _, err := DecodeSnapshot(k, blob[:n]); err == nil {
			t.Fatalf("truncated to %d accepted", n)
		}
		if n < wrapEnd {
			if _, err := SnapshotWrappedMaster(blob[:n]); err == nil {
				t.Fatalf("wrapped master from %d-byte prefix accepted", n)
			}
		}
	}
	if _, err := DecodeSnapshot(keys(t), blob); err == nil {
		t.Fatal("wrong key accepted")
	}
	c := bytes.Clone(blob)
	c[8], c[9], c[10], c[11] = 0xff, 0xff, 0xff, 0xff
	if _, err := SnapshotWrappedMaster(c); err == nil {
		t.Fatal("huge wrapped length accepted")
	}
}
