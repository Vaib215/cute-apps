package crypt

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
)

func testKeys(t testing.TB) (*Keys, []byte) {
	t.Helper()
	m, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := FromMaster(m)
	if err != nil {
		t.Fatal(err)
	}
	return k, m
}

// fast params so tests don't spend seconds in Argon2.
var testParams = argonParams{time: 1, memKiB: 1024, threads: 1}

func TestFromMasterRejectsBadSize(t *testing.T) {
	if _, err := FromMaster(make([]byte, 31)); err == nil {
		t.Fatal("expected error for 31-byte master")
	}
}

func TestDeterministicDerivation(t *testing.T) {
	m := bytes.Repeat([]byte{7}, KeySize)
	a, _ := FromMaster(m)
	b, _ := FromMaster(m)
	if !bytes.Equal(a.enc, b.enc) || !bytes.Equal(a.mac, b.mac) || bytes.Equal(a.enc, a.mac) {
		t.Fatal("derivation not deterministic or enc==mac")
	}
	if a.ChunkID([]byte("x")) != b.ChunkID([]byte("x")) {
		t.Fatal("chunk ids differ for same key")
	}
	other, _ := FromMaster(bytes.Repeat([]byte{8}, KeySize))
	if a.ChunkID([]byte("x")) == other.ChunkID([]byte("x")) {
		t.Fatal("chunk id not keyed")
	}
	if len(a.ChunkID(nil).String()) != 64 {
		t.Fatal("bad hex id")
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	k, _ := testKeys(t)
	for _, n := range []int{0, 1, 100, 1 << 20} {
		p := make([]byte, n)
		rand.Read(p)
		for _, ad := range [][]byte{nil, []byte("ad")} {
			s := k.Seal(p, ad)
			if len(s) != n+Overhead {
				t.Fatalf("len %d want %d", len(s), n+Overhead)
			}
			got, err := k.Open(s, ad)
			if err != nil || !bytes.Equal(got, p) {
				t.Fatalf("round trip n=%d: %v", n, err)
			}
		}
	}
	a, b := k.Seal([]byte("same"), nil), k.Seal([]byte("same"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("nonce reuse: identical ciphertexts")
	}
}

func TestOpenTamper(t *testing.T) {
	k, _ := testKeys(t)
	s := k.Seal([]byte("hello world"), []byte("ad"))
	for i := range s {
		c := bytes.Clone(s)
		c[i] ^= 0x01
		if _, err := k.Open(c, []byte("ad")); err == nil {
			t.Fatalf("tamper at byte %d not detected", i)
		}
	}
	if _, err := k.Open(s, []byte("other")); err == nil {
		t.Fatal("wrong ad accepted")
	}
	if _, err := k.Open(s, nil); err == nil {
		t.Fatal("missing ad accepted")
	}
	for n := 0; n < len(s); n++ {
		if _, err := k.Open(s[:n], []byte("ad")); err == nil {
			t.Fatalf("truncated to %d accepted", n)
		}
	}
	k2, _ := testKeys(t)
	if _, err := k2.Open(s, []byte("ad")); err == nil {
		t.Fatal("wrong key accepted")
	}
}

func TestConcurrentSealOpen(t *testing.T) {
	k, _ := testKeys(t)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				p := bytes.Repeat([]byte{byte(g), byte(i)}, 512+i)
				s := k.Seal(p, []byte{byte(g)})
				got, err := k.Open(s, []byte{byte(g)})
				if err != nil || !bytes.Equal(got, p) {
					t.Errorf("g%d i%d: %v", g, i, err)
					return
				}
				_ = k.ChunkID(p)
			}
		}(g)
	}
	wg.Wait()
}

func TestWrapUnwrap(t *testing.T) {
	_, m := testKeys(t)
	blob, err := wrapMasterWith(m, "correct horse", testParams)
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnwrapMaster(blob, "correct horse")
	if err != nil || !bytes.Equal(got, m) {
		t.Fatalf("unwrap: %v", err)
	}
	if _, err := UnwrapMaster(blob, "wrong"); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong password: got %v", err)
	}
	// tampering anywhere (params, salt, ciphertext) must fail
	for i := 1; i < len(blob); i++ {
		c := bytes.Clone(blob)
		c[i] ^= 0x01
		if _, err := UnwrapMaster(c, "correct horse"); err == nil {
			t.Fatalf("tamper at %d accepted", i)
		}
	}
	for n := 0; n < len(blob); n++ {
		if _, err := UnwrapMaster(blob[:n], "correct horse"); err == nil {
			t.Fatalf("truncated to %d accepted", n)
		}
	}
	c := bytes.Clone(blob)
	c[0] = 9
	if _, err := UnwrapMaster(c, "correct horse"); err == nil {
		t.Fatal("bad version accepted")
	}
}

func TestWrapDefaultParams(t *testing.T) {
	if testing.Short() {
		t.Skip("argon2 default params are slow")
	}
	_, m := testKeys(t)
	blob, err := WrapMaster(m, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if blob[0] != wrapVersion || blob[9] != 4 {
		t.Fatalf("unexpected header %x", blob[:10])
	}
	got, err := UnwrapMaster(blob, "pw")
	if err != nil || !bytes.Equal(got, m) {
		t.Fatalf("unwrap: %v", err)
	}
}

func TestKeychain(t *testing.T) {
	if os.Getenv("CUTEDISK_SKIP_KEYCHAIN") == "1" {
		t.Skip("CUTEDISK_SKIP_KEYCHAIN=1")
	}
	var r [6]byte
	rand.Read(r[:])
	acct := "cutedisk-test-" + hex.EncodeToString(r[:])
	t.Cleanup(func() { _ = DeleteFromKeychain(acct) })

	if _, err := LoadFromKeychain(acct); !errors.Is(err, ErrNoKey) {
		t.Fatalf("missing item: got %v want ErrNoKey", err)
	}
	_, m := testKeys(t)
	if err := SaveToKeychain(acct, m); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFromKeychain(acct)
	if err != nil || !bytes.Equal(got, m) {
		t.Fatalf("load: %v", err)
	}
	// overwrite
	_, m2 := testKeys(t)
	if err := SaveToKeychain(acct, m2); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadFromKeychain(acct); !bytes.Equal(got, m2) {
		t.Fatal("overwrite did not take")
	}
	if err := DeleteFromKeychain(acct); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFromKeychain(acct); !errors.Is(err, ErrNoKey) {
		t.Fatalf("after delete: got %v", err)
	}
	if err := DeleteFromKeychain(acct); err != nil {
		t.Fatalf("deleting missing item: %v", err)
	}
}

func BenchmarkSeal4MiB(b *testing.B) {
	k, _ := testKeys(b)
	p := make([]byte, 4<<20)
	b.SetBytes(int64(len(p)))
	for b.Loop() {
		_ = k.Seal(p, nil)
	}
}

func BenchmarkOpen4MiB(b *testing.B) {
	k, _ := testKeys(b)
	s := k.Seal(make([]byte, 4<<20), nil)
	b.SetBytes(4 << 20)
	for b.Loop() {
		if _, err := k.Open(s, nil); err != nil {
			b.Fatal(err)
		}
	}
}
