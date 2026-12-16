// Package crypt holds Cute Disk's keys and authenticated encryption.
//
// One random 32-byte master key per disk. Subkeys are derived with HKDF-SHA256:
// "cutedisk enc v1" (AES-256-GCM sealing) and "cutedisk mac v1" (HMAC-SHA256 chunk IDs).
// The master key lives in the macOS Keychain; a password-wrapped copy (Argon2id) travels
// with every index snapshot so a new Mac can restore with only the password.
//
// SIGNATURES IN THIS FILE ARE A CONTRACT used by other packages. Do not change them.
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/keybase/go-keychain"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/hkdf"
)

var (
	ErrBadPassword = errors.New("crypt: wrong password")
	ErrNoKey       = errors.New("crypt: no key in keychain")
	// ErrKeychainDenied: the person cancelled or denied macOS's "wants to access key"
	// prompt (or it couldn't be shown). Asking again right away would just nag.
	ErrKeychainDenied = errors.New("crypt: Keychain access was not allowed")
)

// errSecUserCanceled (-128) isn't among go-keychain's named errors.
const errSecUserCanceled = keychain.Error(-128)

const (
	KeySize  = 32
	Overhead = 12 + 16 // GCM nonce + tag added by Seal
)

// ID identifies a chunk: HMAC-SHA256(macKey, plaintext). Keyed so equal content
// is deduplicated without leaking plaintext hashes.
type ID [32]byte

func (id ID) String() string { return hex.EncodeToString(id[:]) }

// Keys are the derived subkeys. Safe for concurrent use.
type Keys struct {
	enc  []byte
	mac  []byte
	aead cipher.AEAD // built once in FromMaster; AEAD Seal/Open are concurrency-safe
}

const nonceSize = 12

var errShort = errors.New("crypt: sealed data too short")

// NewMasterKey returns 32 random bytes.
func NewMasterKey() ([]byte, error) {
	k := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, k); err != nil {
		return nil, fmt.Errorf("crypt: random master key: %w", err)
	}
	return k, nil
}

// FromMaster derives subkeys from a master key.
func FromMaster(master []byte) (*Keys, error) {
	if len(master) != KeySize {
		return nil, fmt.Errorf("crypt: master key must be %d bytes, got %d", KeySize, len(master))
	}
	enc, err := derive(master, "cutedisk enc v1")
	if err != nil {
		return nil, err
	}
	mac, err := derive(master, "cutedisk mac v1")
	if err != nil {
		return nil, err
	}
	aead, err := newGCM(enc)
	if err != nil {
		return nil, err
	}
	return &Keys{enc: enc, mac: mac, aead: aead}, nil
}

func derive(master []byte, info string) ([]byte, error) {
	out := make([]byte, KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, master, nil, []byte(info)), out); err != nil {
		return nil, fmt.Errorf("crypt: hkdf %q: %w", info, err)
	}
	return out, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypt: aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypt: gcm: %w", err)
	}
	return aead, nil
}

// ChunkID returns HMAC-SHA256(macKey, plain).
func (k *Keys) ChunkID(plain []byte) ID {
	m := hmac.New(sha256.New, k.mac)
	m.Write(plain)
	var id ID
	m.Sum(id[:0])
	return id
}

// Seal encrypts plain with AES-256-GCM and a random nonce, binding ad (may be nil).
// Output: nonce(12) || ciphertext || tag(16); len = len(plain)+Overhead.
func (k *Keys) Seal(plain, ad []byte) []byte {
	return sealWith(k.aead, plain, ad)
}

func sealWith(aead cipher.AEAD, plain, ad []byte) []byte {
	out := make([]byte, nonceSize, len(plain)+Overhead)
	if _, err := io.ReadFull(rand.Reader, out); err != nil {
		// crypto/rand never fails on supported platforms; a failure here is unrecoverable.
		panic("crypt: crypto/rand failed: " + err.Error())
	}
	return aead.Seal(out, out[:nonceSize], plain, ad)
}

// Open reverses Seal; fails if the data or ad was tampered with.
func (k *Keys) Open(sealed, ad []byte) ([]byte, error) {
	return openWith(k.aead, sealed, ad)
}

func openWith(aead cipher.AEAD, sealed, ad []byte) ([]byte, error) {
	if len(sealed) < Overhead {
		return nil, errShort
	}
	plain, err := aead.Open(nil, sealed[:nonceSize], sealed[nonceSize:], ad)
	if err != nil {
		return nil, errors.New("crypt: authentication failed")
	}
	return plain, nil
}

// Wrapped-master blob layout (all integers little-endian):
//
//	version(1)=1 | time u32 | memory KiB u32 | threads u8 | salt(16) | sealed(master)
//
// The sealed part uses AES-256-GCM under the Argon2id-derived key with the header
// (everything before it) as additional data, so tampered params fail like a bad password.
const (
	wrapVersion   = 1
	wrapSaltSize  = 16
	wrapHeaderLen = 1 + 4 + 4 + 1 + wrapSaltSize

	defaultArgonTime    = 3
	defaultArgonMemKiB  = 64 * 1024
	defaultArgonThreads = 4

	// Sanity caps so a corrupt/hostile blob can't make us allocate absurd memory.
	maxArgonTime   = 64
	maxArgonMemKiB = 4 * 1024 * 1024 // 4 GiB
)

var errBadWrapped = errors.New("crypt: malformed wrapped master key")

type argonParams struct {
	time, memKiB uint32
	threads      uint8
}

var wrapParams = argonParams{defaultArgonTime, defaultArgonMemKiB, defaultArgonThreads}

// WrapMaster encrypts master under a password-derived key (Argon2id, random salt,
// parameters stored in the blob so they can change later).
func WrapMaster(master []byte, password string) ([]byte, error) {
	return wrapMasterWith(master, password, wrapParams)
}

func wrapMasterWith(master []byte, password string, p argonParams) ([]byte, error) {
	if len(master) != KeySize {
		return nil, fmt.Errorf("crypt: master key must be %d bytes, got %d", KeySize, len(master))
	}
	hdr := make([]byte, wrapHeaderLen, wrapHeaderLen+KeySize+Overhead)
	hdr[0] = wrapVersion
	binary.LittleEndian.PutUint32(hdr[1:], p.time)
	binary.LittleEndian.PutUint32(hdr[5:], p.memKiB)
	hdr[9] = p.threads
	salt := hdr[10:wrapHeaderLen]
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("crypt: random salt: %w", err)
	}
	aead, err := newGCM(argon2.IDKey([]byte(password), salt, p.time, p.memKiB, p.threads, KeySize))
	if err != nil {
		return nil, err
	}
	return append(hdr, sealWith(aead, master, hdr)...), nil
}

// UnwrapMaster reverses WrapMaster; returns ErrBadPassword on a wrong password.
func UnwrapMaster(blob []byte, password string) ([]byte, error) {
	if len(blob) != wrapHeaderLen+KeySize+Overhead {
		return nil, errBadWrapped
	}
	if blob[0] != wrapVersion {
		return nil, fmt.Errorf("crypt: unsupported wrapped key version %d", blob[0])
	}
	t := binary.LittleEndian.Uint32(blob[1:])
	m := binary.LittleEndian.Uint32(blob[5:])
	th := blob[9]
	if t == 0 || t > maxArgonTime || m < 8*uint32(max(th, 1)) || m > maxArgonMemKiB || th == 0 {
		return nil, errBadWrapped
	}
	hdr := blob[:wrapHeaderLen]
	aead, err := newGCM(argon2.IDKey([]byte(password), hdr[10:], t, m, th, KeySize))
	if err != nil {
		return nil, err
	}
	master, err := openWith(aead, blob[wrapHeaderLen:], hdr)
	if err != nil {
		return nil, ErrBadPassword
	}
	return master, nil
}

// Keychain storage (generic password item, service "Cute Disk", given account).
const keychainService = "Cute Disk"

func SaveToKeychain(account string, master []byte) error {
	if len(master) != KeySize {
		return fmt.Errorf("crypt: master key must be %d bytes, got %d", KeySize, len(master))
	}
	item := keychain.NewGenericPassword(keychainService, account, keychainService, master, "")
	item.SetSynchronizable(keychain.SynchronizableNo)
	item.SetAccessible(keychain.AccessibleWhenUnlockedThisDeviceOnly)
	err := keychain.AddItem(item)
	if errors.Is(err, keychain.ErrorDuplicateItem) {
		query := keychain.NewItem()
		query.SetSecClass(keychain.SecClassGenericPassword)
		query.SetService(keychainService)
		query.SetAccount(account)
		update := keychain.NewItem()
		update.SetData(master)
		err = keychain.UpdateItem(query, update)
	}
	if err != nil {
		return fmt.Errorf("crypt: keychain save: %w", err)
	}
	return nil
}

// LoadFromKeychain returns ErrNoKey if absent.
func LoadFromKeychain(account string) ([]byte, error) {
	query := keychain.NewItem()
	query.SetSecClass(keychain.SecClassGenericPassword)
	query.SetService(keychainService)
	query.SetAccount(account)
	query.SetMatchLimit(keychain.MatchLimitOne)
	query.SetReturnData(true)
	res, err := keychain.QueryItem(query)
	if err != nil {
		if errors.Is(err, keychain.ErrorItemNotFound) {
			return nil, ErrNoKey
		}
		if errors.Is(err, errSecUserCanceled) || errors.Is(err, keychain.ErrorAuthFailed) || errors.Is(err, keychain.ErrorInteractionNotAllowed) {
			return nil, fmt.Errorf("%w (%v)", ErrKeychainDenied, err)
		}
		return nil, fmt.Errorf("crypt: keychain load: %w", err)
	}
	if len(res) == 0 {
		return nil, ErrNoKey
	}
	if len(res[0].Data) != KeySize {
		return nil, fmt.Errorf("crypt: keychain item has %d bytes, want %d", len(res[0].Data), KeySize)
	}
	return res[0].Data, nil
}

// DeleteFromKeychain removes the item; deleting a missing item is not an error.
func DeleteFromKeychain(account string) error {
	err := keychain.DeleteGenericPasswordItem(keychainService, account)
	if err != nil && !errors.Is(err, keychain.ErrorItemNotFound) {
		return fmt.Errorf("crypt: keychain delete: %w", err)
	}
	return nil
}
