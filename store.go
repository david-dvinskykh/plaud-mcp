package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// session is everything needed to call the API. Plaud rotates the workspace
// refresh token on every renewal, so the newest one must survive restarts.
type session struct {
	APIBase          string    `json:"api_base"`
	WorkspaceID      string    `json:"workspace_id"`
	MemberID         string    `json:"member_id"`
	Token            string    `json:"token"`
	Expires          time.Time `json:"expires"`
	RefreshToken     string    `json:"refresh_token"`
	RefreshExpires   time.Time `json:"refresh_expires"`
	UserToken        string    `json:"user_token,omitempty"`
	UserRefreshToken string    `json:"user_refresh_token,omitempty"`
	DeviceID         string    `json:"device_id"`
	// Seed is a hash of the PLAUD_REFRESH_TOKEN this session started from. A
	// different value in the environment means the person supplied a new one.
	Seed string `json:"seed,omitempty"`
}

// store keeps the session in one AES-256-GCM file. Several server processes
// can share it: MetaMCP starts more than one.
type store struct {
	dir string
	key [32]byte
}

func openStore(dir, passphrase string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state directory: %w", err)
	}
	s := &store{dir: dir}
	if passphrase != "" {
		s.key = sha256.Sum256([]byte(passphrase))
		return s, nil
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	path := filepath.Join(dir, "key")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		b = make([]byte, 32)
		rand.Read(b)
		err = writeFile(path, b)
	}
	if err != nil {
		return nil, fmt.Errorf("state key: %w", err)
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("state key %s is damaged", path)
	}
	copy(s.key[:], b)
	return s, nil
}

// lock serialises session renewal between processes.
func (s *store) lock() (func(), error) {
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("state lock: %w", err)
	}
	return func() { f.Close() }, nil
}

func (s *store) path() string { return filepath.Join(s.dir, "session.enc") }

func (s *store) aead() cipher.AEAD {
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		panic(err) // the key is always 32 bytes
	}
	g, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return g
}

// load returns nil when there is no saved session.
func (s *store) load() (*session, error) {
	b, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.aead().Open(nil, nil, b, nil)
	if err != nil {
		return nil, errors.New("the saved session cannot be decrypted (was PLAUD_STATE_KEY changed?)")
	}
	var out session
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, errors.New("the saved session is damaged")
	}
	return &out, nil
}

func (s *store) save(v *session) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(s.path(), s.aead().Seal(nil, nil, b, nil))
}

func (s *store) clear() error {
	if err := os.Remove(s.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
