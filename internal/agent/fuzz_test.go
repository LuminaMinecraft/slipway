package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzConfigLoad(f *testing.F) {
	for _, s := range []string{`{"dir":"/tmp/x","store":"dir:/tmp/y","keys":["bad"],"service":{"app":"web"}}`, `{}`, `[]`, `{"dir":null}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<20 {
			return
		}
		d := t.TempDir()
		p := filepath.Join(d, "config.json")
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = LoadConfig(p)
	})
}
