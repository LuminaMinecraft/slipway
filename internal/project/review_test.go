package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Found by the review before v0.1.0-rc.3.
func TestRustVersionGuard(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("needs cargo")
	}
	d := t.TempDir()
	for _, p := range []string{"", "child/"} {
		os.MkdirAll(filepath.Join(d, p, "src"), 0755)
		os.WriteFile(filepath.Join(d, p, "src/lib.rs"), nil, 0644)
		s := "[package]\nname='child'\nversion='2.0.0'\n"
		if p == "" {
			s = "[package]\nname='root'\nversion='1.0.0'\n[workspace]\nmembers=['child']\n"
		}
		os.WriteFile(filepath.Join(d, p, "Cargo.toml"), []byte(s), 0644)
	}
	t.Setenv("VERSION", "2.0.0")
	cmd := exec.Command("sh", "-c", registries["rust"][0]+"; "+registries["rust"][1])
	cmd.Dir = d
	if out, e := cmd.CombinedOutput(); e == nil {
		t.Errorf("accepted root 1.0.0 for 2.0.0: %s", out)
	} else {
		t.Log(string(out))
	}
	t.Setenv("VERSION", "1.0.0")
	cmd = exec.Command("sh", "-c", registries["rust"][0]+"; "+registries["rust"][1])
	cmd.Dir = d
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Errorf("refused the right version: %s", out)
	}
}
