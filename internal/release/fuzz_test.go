package release

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"testing"
)

func FuzzOpenAndValidation(f *testing.F) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	m := Manifest{Schema: Schema, App: "app", Version: "1.0.0", Artifacts: []Artifact{{Target: "any", File: "a.tgz", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 1}}}
	good, _ := Seal(KindManifest, m, priv)
	f.Add(good)
	f.Add([]byte(`{"payload":null,"sig":null}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var out Manifest
		_, _ = Open(KindManifest, b, []ed25519.PublicKey{pub}, &out)
		_ = out.Validate()
		var p Pointer
		_ = json.Unmarshal(b, &p)
		_ = p.Validate()
	})
}

func FuzzCompareOrdering(f *testing.F) {
	f.Add("1.0.0-alpha", "1.0.0", "1.0.0-alpha.1")
	f.Add("0", "1", "2")
	f.Fuzz(func(t *testing.T, a, b, c string) {
		ab, ok1 := Compare(a, b)
		ba, ok2 := Compare(b, a)
		if ok1 && ok2 && sign(ab) != -sign(ba) {
			t.Fatalf("antisymmetry: %q %q: %d %d", a, b, ab, ba)
		}
		ab, o1 := Compare(a, b)
		bc, o2 := Compare(b, c)
		ac, o3 := Compare(a, c)
		if o1 && o2 && o3 && ab <= 0 && bc <= 0 && ac > 0 {
			t.Fatalf("transitivity: %q <= %q <= %q but %q > %q", a, b, c, a, c)
		}
	})
}
func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}

func FuzzChannelFor(f *testing.F) {
	for _, s := range []string{"1.0.0", "1.0.0-rc.1", "1.0.0-1", "garbage"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c := ChannelFor(s)
		if c != "" && CheckChannel(c) != nil {
			t.Fatalf("invalid channel %q", c)
		}
	})
}
