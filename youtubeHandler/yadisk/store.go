package yadisk

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type token struct {
	Access    string    `json:"access_token"`
	Refresh   string    `json:"refresh_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type store struct {
	dir   string
	appID string
	key   cipher.AEAD
}

func openStore(dir, appID, secret string) (store, error) {
	raw, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || len(raw) != 32 {
		return store{}, errors.New("DISK_TOKEN_KEY must be 32 bytes encoded as base64")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return store{}, err
	}
	key, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return store{}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return store{}, err
	}
	return store{dir: dir, appID: appID, key: key}, nil
}

func (s store) path(userID int64) string {
	return filepath.Join(s.dir, fmt.Sprintf("%d.bin", userID))
}

// Binding the token to the app and Telegram user prevents swapping token files.
func (s store) binding(userID int64) []byte {
	return []byte(fmt.Sprintf("%s/%d", s.appID, userID))
}

func (s store) load(userID int64) (token, error) {
	data, err := os.ReadFile(s.path(userID))
	if err != nil {
		return token{}, err
	}
	data, err = s.key.Open(nil, nil, data, s.binding(userID))
	if err != nil {
		return token{}, err
	}
	var saved token
	err = json.Unmarshal(data, &saved)
	return saved, err
}

func (s store) save(userID int64, t token) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	encrypted := s.key.Seal(nil, nil, data, s.binding(userID))
	f, err := os.CreateTemp(s.dir, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(encrypted)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path(userID))
}
