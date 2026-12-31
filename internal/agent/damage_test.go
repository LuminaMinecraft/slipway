package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppOnIPv6Loopback(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "ipv6")
	f.start(f.config(Config{}), nil)
	f.serves("1")
}

func TestDamagedStateUsesBackup(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	r := f.start(c, nil)
	f.serves("1")
	f.service("2", "exit")
	f.blocked(c, "web", "2")
	r.stop()
	os.Rename(string(f.st), string(f.st)+".gone") // and no store to ask
	os.WriteFile(statePath(c.Dir), []byte("{"), 0o644)
	r = f.start(c, nil)
	f.serves("1")
	if f.state(c).app("web").Bad["2"] == "" {
		t.Error("the list of blocked versions was lost")
	}
	r.stop()

	// Both copies damaged: start over, as long as the store is there.
	os.Rename(string(f.st)+".gone", string(f.st))
	f.service("3", "")
	os.WriteFile(statePath(c.Dir), nil, 0o644)
	os.WriteFile(backupPath(c.Dir), []byte("null"), 0o644)
	f.start(c, nil)
	f.serves("3")
	if _, err := os.Stat(statePath(c.Dir) + ".damaged"); err != nil {
		t.Error("the damaged file was not kept for a look")
	}
}

func TestDeletedReleaseComesBack(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	r := f.start(c, nil)
	f.serves("1")
	f.service("2", "")
	f.serves("2")
	r.stop()
	active := *f.state(c).app("web").Active

	for name, damage := range map[string]func(){
		"deleted":          func() { os.RemoveAll(c.home(active)) },
		"no files":         func() { os.RemoveAll(c.files(active)) },
		"bad release.json": func() { os.WriteFile(filepath.Join(c.home(active), "release.json"), nil, 0o644) },
	} {
		damage()
		r = f.start(c, nil)
		f.eventually(name+": reinstalled", func() bool { return f.get("/") == "2" })
		r.stop()
	}

	// Without the store, the previous version has to do. The newer one returns with the store.
	os.Rename(string(f.st), string(f.st)+".gone")
	os.RemoveAll(c.home(active))
	f.start(c, nil)
	f.serves("1")
	os.Rename(string(f.st)+".gone", string(f.st))
	f.serves("2")
}

// Losing slipway's copy of a plugin must not take the plugin away from the server.
func TestPluginOutlivesItsRelease(t *testing.T) {
	t.Parallel()
	f := setup(t)
	c := f.config(Config{Run: appRun(), Plugins: []Follow{{App: "shop", To: "plugins"}}})
	f.publish("shop", "1", map[string]string{"shop.jar": "ok"}, nil, "stable")
	r := f.start(c, nil)
	jar := filepath.Join(c.Data, "plugins", "shop.jar")
	f.eventually("plugin", func() bool { _, err := os.Stat(jar); return err == nil && f.get("/") == "" })
	r.stop()
	os.Rename(string(f.st), string(f.st)+".gone")
	os.RemoveAll(c.home(*f.state(c).app("shop").Active))
	f.start(c, nil)
	f.eventually("host", func() bool { return f.get("/") == "" })
	time.Sleep(300 * time.Millisecond)
	if b, _ := os.ReadFile(jar); string(b) != "ok" {
		t.Errorf("the plugin is gone: %q", b)
	}
}
