package bundle

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func FuzzUnpackAndPackRoundTrip(f *testing.F) {
	f.Add([]byte("not a tarball"), int64(32))
	f.Fuzz(func(t *testing.T, data []byte, limit int64) {
		if limit < -1 || limit > 1<<20 {
			return
		}
		base := t.TempDir()
		dest := filepath.Join(base, "dest")
		_ = os.Mkdir(dest, 0755)
		before := map[string]bool{}
		_ = filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				before[p] = true
			}
			return nil
		})
		unpackErr := Unpack(bytes.NewReader(data), dest, limit)
		_ = filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				if _, ok := before[p]; !ok && !filepath.IsLocal(mustRel(dest, p)) {
					t.Fatalf("escaped destination: %s", p)
				}
			}
			return nil
		})
		if unpackErr == nil && limit >= 0 {
			var total int64
			_ = filepath.Walk(dest, func(_ string, info os.FileInfo, err error) error {
				if err == nil && info.Mode().IsRegular() {
					total += info.Size()
				}
				return nil
			})
			if total > limit {
				t.Fatalf("successful unpack wrote %d bytes above limit %d", total, limit)
			}
		}
	})
}

func FuzzPackUnpackRoundTrip(f *testing.F) {
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, contents []byte) {
		if len(contents) > 1<<16 {
			return
		}
		root := t.TempDir()
		_ = os.WriteFile(filepath.Join(root, "item"), contents, 0600)
		var archive bytes.Buffer
		_, err := Pack(&archive, root, []File{{From: "item"}}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		dst := t.TempDir()
		if err := Unpack(&archive, dst, int64(len(contents))); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "item"))
		if err != nil || !bytes.Equal(got, contents) {
			t.Fatalf("roundtrip mismatch: %v", err)
		}
	})
}

func mustRel(root, p string) string {
	r, e := filepath.Rel(root, p)
	if e != nil {
		return ".."
	}
	return r
}
