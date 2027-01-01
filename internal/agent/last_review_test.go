package agent

// Found by the last check before v0.1.0-rc.3.

import (
	"os"
	"strings"
	"testing"
)

func TestUnreadableFileIsKept(t *testing.T) {
	c := twoVersions(t).cfg
	p := c.Data + "/one.jar"
	if err := os.WriteFile(p, []byte("admin"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0000); err != nil {
		t.Fatal(err)
	}
	_ = c.syncPlugins(map[string]Installed{"p": two}, t.Logf)
	if _, err := os.Stat(p); os.IsNotExist(err) {
		if _, err := os.Stat(p + ".slipway-old"); os.IsNotExist(err) {
			t.Fatal("original and backup missing")
		}
	}
}
func TestVeryLongFileName(t *testing.T) {
	c := twoVersions(t).cfg
	name := strings.Repeat("a", 244) + ".jar"
	put(t, c, two, name, "binary\x00")
	applyVersion(t, c, two)
	if err := os.WriteFile(c.Data+"/"+name, []byte("admin"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = c.syncPlugins(map[string]Installed{"p": one}, t.Logf)
}
