package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	pubPrefix = "slipway-pub-"
	keyPrefix = "slipway-key-"

	KindManifest = "manifest"
	KindPointer  = "pointer"
)

// envelope carries the exact signed bytes, so verification never depends on re-encoding JSON.
type envelope struct {
	Payload []byte `json:"payload"`
	Sig     []byte `json:"sig"`
}

// message binds the signature to a document kind so a manifest can never pass as a pointer.
func message(kind string, payload []byte) []byte {
	return append([]byte("slipway/v1/"+kind+"\n"), payload...)
}

// Seal signs v and returns the document to publish.
func Seal(kind string, v interface{ Validate() error }, key ed25519.PrivateKey) ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{Payload: payload, Sig: ed25519.Sign(key, message(kind, payload))})
}

// Open verifies data against the trusted keys BEFORE decoding it into out, and returns the
// sha256 of the signed payload.
func Open(kind string, data []byte, trusted []ed25519.PublicKey, out interface{ Validate() error }) (string, error) {
	var e envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return "", fmt.Errorf("%s is not a signed document: %w", kind, err)
	}
	ok := false
	for _, k := range trusted {
		ok = ok || ed25519.Verify(k, message(kind, e.Payload), e.Sig)
	}
	if !ok {
		return "", fmt.Errorf("%s signature is not from a trusted key; compare \"keys\" with what slipway pubkey prints where you publish", kind)
	}
	dec := json.NewDecoder(bytes.NewReader(e.Payload))
	if err := dec.Decode(out); err != nil {
		return "", fmt.Errorf("decode %s: %w", kind, err)
	}
	sum := sha256.Sum256(e.Payload)
	return hex.EncodeToString(sum[:]), out.Validate()
}

// NewKey returns a fresh key pair in text form.
func NewKey() (private, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return keyPrefix + base64.RawURLEncoding.EncodeToString(priv.Seed()), FormatPublic(pub), nil
}

func FormatPublic(k ed25519.PublicKey) string {
	return pubPrefix + base64.RawURLEncoding.EncodeToString(k)
}

func ParsePublic(s string) (ed25519.PublicKey, error) {
	b, err := decodeKey(s, pubPrefix, ed25519.PublicKeySize)
	return ed25519.PublicKey(b), err
}

func ParsePrivate(s string) (ed25519.PrivateKey, error) {
	b, err := decodeKey(s, keyPrefix, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// IsPrivateKeyFile reports whether a file holds a slipway private key.
func IsPrivateKeyFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 64)
	n, _ := io.ReadFull(f, b)
	return strings.HasPrefix(strings.TrimSpace(string(b[:n])), keyPrefix)
}

// decodeKey never includes the input in its errors: it may be a private key.
func decodeKey(s, prefix string, size int) ([]byte, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
	if !ok {
		return nil, fmt.Errorf("key does not start with %q", prefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(b) != size {
		return nil, errors.New("key is incomplete or has extra characters after it")
	}
	return b, nil
}
