package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(src, "node_modules/.bin"), 0o755)
	os.WriteFile(filepath.Join(src, "node_modules/tool.js"), []byte("x"), 0o755)
	os.Symlink("../tool.js", filepath.Join(src, "node_modules/.bin/tool"))
	os.WriteFile(filepath.Join(src, "app-1.jar"), []byte("jar"), 0o600)
	files := []File{{From: "node_modules"}, {From: "app-*.jar", To: "app.jar"}}
	var a, b bytes.Buffer
	n, err := Pack(&a, src, files, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pack(&b, src, files, func(string) {}); err != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("packing twice gave different bytes", err)
	}
	if err := Unpack(bytes.NewReader(a.Bytes()), dst, n); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "node_modules/.bin/tool")); string(got) != "x" {
		t.Error("symlink was lost")
	}
	if i, err := os.Stat(filepath.Join(dst, "node_modules/tool.js")); err != nil || i.Mode()&0o111 == 0 {
		t.Error("executable bit was lost", err)
	}
	if err := Unpack(bytes.NewReader(a.Bytes()), t.TempDir(), n-1); err == nil {
		t.Error("size limit was not enforced")
	}
}

func TestUnpackStaysInside(t *testing.T) {
	for name, hs := range map[string][]tar.Header{
		"dotdot":       {{Name: "../evil", Typeflag: tar.TypeReg}},
		"absolute":     {{Name: "/tmp/evil", Typeflag: tar.TypeReg}},
		"link out":     {{Name: "l", Linkname: "../..", Typeflag: tar.TypeSymlink}},
		"link abs":     {{Name: "l", Linkname: "/etc", Typeflag: tar.TypeSymlink}},
		"hard link":    {{Name: "l", Linkname: "/etc/passwd", Typeflag: tar.TypeLink}},
		"device":       {{Name: "d", Typeflag: tar.TypeChar}},
		"chained link": {{Name: "a/b", Linkname: "..", Typeflag: tar.TypeSymlink}, {Name: "c", Linkname: "a/b/../..", Typeflag: tar.TypeSymlink}, {Name: "c/evil", Typeflag: tar.TypeReg}},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, h := range hs {
			tw.WriteHeader(&h)
		}
		tw.Close()
		gz.Close()
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		os.Mkdir(dest, 0o755)
		if err := Unpack(&buf, dest, 1<<20); err == nil {
			t.Errorf("%s was accepted", name)
		}
		if _, err := os.Lstat(filepath.Join(parent, "evil")); err == nil {
			t.Errorf("%s wrote outside the release", name)
		}
	}
}

func TestSecretsAreLeftOut(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, f := range []string{"src/app.js", "src/.env", "src/.env.production", "src/.env.example", "src/.git/config", "node_modules/x/.env", ".npmrc", "keep/.env"} {
		os.MkdirAll(filepath.Dir(filepath.Join(src, f)), 0o755)
		os.WriteFile(filepath.Join(src, f), []byte("x"), 0o644)
	}
	var buf bytes.Buffer
	var left []string
	n, err := Pack(&buf, src, []File{{From: "src"}, {From: "node_modules"}, {From: ".n*"}, {From: "keep/.env"}}, func(s string) { left = append(left, s) })
	if err != nil {
		t.Fatal(err)
	}
	if err := Unpack(&buf, dst, n); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]bool{"src/app.js": true, "src/.env.example": true, "node_modules/x/.env": false, "keep/.env": true, "src/.env": false, "src/.env.production": false, "src/.git/config": false, ".npmrc": false} {
		if _, err := os.Stat(filepath.Join(dst, f)); (err == nil) != want {
			t.Errorf("%s packed: %v, want %v", f, err == nil, want)
		}
	}
	if len(left) != 4 {
		t.Errorf("reported %q", left)
	}
}
