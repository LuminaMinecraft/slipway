package bundle

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// Found by the review before v0.1.0-rc.3.
func TestPrivateKeyIsLeftOut(t *testing.T) {
	d, out := t.TempDir(), t.TempDir()
	os.Mkdir(filepath.Join(d, "app"), 0755)
	os.WriteFile(filepath.Join(d, "app/index.js"), []byte("x"), 0o644)
	_, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	os.WriteFile(filepath.Join(d, "app/server.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600)
	var b bytes.Buffer
	n, e := Pack(&b, d, []File{{From: "app"}}, func(string) {})
	if e != nil {
		t.Fatal(e)
	}
	if e = Unpack(&b, out, n); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(out, "app/server.pem")); e == nil {
		t.Error("PEM included")
	}
}
