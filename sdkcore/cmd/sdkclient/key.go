// SPDX-License-Identifier: MPL-2.0

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const keyPEMType = "PRIVATE KEY"

// fileKey is a connectcore.InstallationKey kept in a file: the headless
// host's stand-in for the Android Keystore and the iOS Keychain. The key is a
// P-256 private key in PKCS #8, readable by the owner only. It is created on
// first use and never replaced, because a new key is a new installation.
type fileKey struct {
	path string

	once sync.Once
	key  *ecdsa.PrivateKey
	err  error
}

func (k *fileKey) load() (*ecdsa.PrivateKey, error) {
	k.once.Do(func() { k.key, k.err = loadOrCreateKey(k.path) })
	return k.key, k.err
}

// PublicKey returns the DER SubjectPublicKeyInfo of the public key.
func (k *fileKey) PublicKey() ([]byte, error) {
	key, err := k.load()
	if err != nil {
		return nil, err
	}
	return x509.MarshalPKIXPublicKey(&key.PublicKey)
}

// Sign returns the raw 64-byte r‖s signature over digest.
func (k *fileKey) Sign(digest []byte) ([]byte, error) {
	key, err := k.load()
	if err != nil {
		return nil, err
	}
	r, s, err := ecdsa.Sign(rand.Reader, key, digest)
	if err != nil {
		return nil, err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

func loadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		block, _ := pem.Decode(data)
		if block == nil || block.Type != keyPEMType {
			return nil, fmt.Errorf("%s is not a PEM private key", path)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		key, ok := parsed.(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, fmt.Errorf("%s is not a P-256 key", path)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// O_EXCL: two first runs must not each believe they created the key.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := pem.Encode(file, &pem.Block{Type: keyPEMType, Bytes: der}); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return key, nil
}
