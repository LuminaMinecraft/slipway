package project

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzSlipwayJSONLoad(f *testing.F) {
	for _, s := range []string{`{"app":"web","files":[{"from":"x"}]}`, `{}`, `[]`, `{"app":null}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<20 {
			return
		}
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, FileName), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = Load(d)
	})
}
