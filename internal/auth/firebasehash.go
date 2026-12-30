package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/scrypt"
)

// FirebaseHash holds the parameters of a Firebase project's password hashes,
// as the Firebase console shows them (Authentication, Users, Password hash
// parameters). Every project has its own.
type FirebaseHash struct {
	// SignerKeyFile holds base64_signer_key. It is a secret: with it and the
	// hashes, passwords can be guessed offline.
	SignerKeyFile string `json:"signerKeyFile"`
	// SaltSeparator is base64_salt_separator.
	SaltSeparator string `json:"saltSeparator"`
	Rounds        int    `json:"rounds"`
	MemCost       int    `json:"memCost"`

	signerKey, separator []byte
}

// load reads the key and checks the parameters.
func (h *FirebaseHash) load() error {
	raw, err := os.ReadFile(h.SignerKeyFile)
	if err != nil {
		return fmt.Errorf("firebaseHash: signerKeyFile: %w", err)
	}
	if h.signerKey, err = anyBase64(strings.TrimSpace(string(raw))); err != nil || len(h.signerKey) == 0 {
		return errors.New("firebaseHash: signerKeyFile doesn't hold a base64_signer_key")
	}
	if h.separator, err = anyBase64(h.SaltSeparator); err != nil {
		return errors.New("firebaseHash: saltSeparator is no base64")
	}
	// Firebase's own limits.
	if h.Rounds < 1 || h.Rounds > 8 || h.MemCost < 1 || h.MemCost > 14 {
		return errors.New("firebaseHash: rounds is 1 to 8 and memCost 1 to 14")
	}
	return nil
}

// matches reports whether password has this hash. Firebase derives an AES key
// from the password with scrypt, and the hash is the signer key encrypted
// with it.
func (h *FirebaseHash) matches(password string, stored passwordHash) (bool, error) {
	key, err := scrypt.Key([]byte(password), append(append([]byte{}, stored.salt...), h.separator...), 1<<h.MemCost, h.Rounds, 1, 64)
	if err != nil {
		return false, err
	}
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		return false, err
	}
	got := make([]byte, len(h.signerKey))
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(got, h.signerKey)
	return subtle.ConstantTimeCompare(got, stored.hash) == 1, nil
}

// passwordHash is one user's Firebase password hash.
type passwordHash struct{ salt, hash []byte }

// hashAttribute is the attribute of a realm's user that keeps their Firebase
// hash until they first sign in: {salt}:{hash}, both base64.
const hashAttribute = "flyerbase_firebase_hash"

func (h passwordHash) String() string {
	return base64.StdEncoding.EncodeToString(h.salt) + ":" + base64.StdEncoding.EncodeToString(h.hash)
}

func parsePasswordHash(s string) (passwordHash, error) {
	salt, hash, _ := strings.Cut(s, ":")
	return exportedHash(salt, hash)
}

// redacted is what an export has instead of the hashes if whoever made it may
// not read them.
const redacted = "REDACTED"

// exportedHash reads a user's hash and salt from an export. The error says why
// it can't be carried over.
func exportedHash(salt, hash string) (passwordHash, error) {
	var h passwordHash
	var err error
	if h.hash, err = anyBase64(hash); err != nil || len(h.hash) == 0 {
		return h, errors.New("the hash can't be read")
	}
	if string(h.hash) == redacted {
		return h, errors.New("the export has no hashes, since whoever made it may not read them")
	}
	if h.salt, err = anyBase64(salt); err != nil || len(h.salt) == 0 {
		return h, errors.New("the hash has no salt, so it isn't Firebase's own")
	}
	return h, nil
}

// anyBase64 reads base64 with either alphabet, with or without padding.
func anyBase64(s string) ([]byte, error) {
	s = strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(s, "="))
	return base64.RawStdEncoding.DecodeString(s)
}
