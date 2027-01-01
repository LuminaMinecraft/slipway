package agent

// Found by the server review before v0.1.0-rc.3.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

var one = Installed{"p", "1", "1"}
var two = Installed{"p", "2", "2"}

func twoVersions(t *testing.T) *agent {
	a := script(t, "exec sleep 10", release.Ready{})
	put(t, a.cfg, one, "one.jar", "one\x00")
	put(t, a.cfg, two, "two.jar", "two\x00")
	applyVersion(t, a.cfg, one)
	return a
}
func applyVersion(t *testing.T, c *Config, i Installed) {
	t.Helper()
	if e := c.syncPlugins(map[string]Installed{"p": i}, t.Logf); e != nil {
		t.Fatal(e)
	}
}
func TestServerLoss(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		c := twoVersions(t).cfg
		m, _ := c.loadOwned()
		if legacy {
			m["one.jar"] = ownedFile{App: "p", ID: "1"}
			os.RemoveAll(c.files(one))
		} else {
			sum, _, _ := sumFile(os.DirFS(c.files(two)), "two.jar")
			m["two.jar"] = ownedFile{App: "p", Pending: sum}
		}
		if e := c.saveOwned(m); e != nil {
			t.Fatal(e)
		}
		path := c.Data + "/two.jar"
		v := one
		if legacy {
			path = c.Data + "/one.jar"
			v = two
		}
		if e := os.WriteFile(path, []byte("mine"), 0644); e != nil {
			t.Fatal(e)
		}
		applyVersion(t, c, v)
		b, _ := os.ReadFile(path + ".slipway-old")
		if string(b) != "mine" {
			_, e := os.Stat(path)
			t.Errorf("legacy=%v original=%v backup=%q", legacy, e, b)
		}
	}
}
func TestServerPin(t *testing.T) {
	a := twoVersions(t)
	a.cfg.Plugins[0].Pin = "3"
	a.st.app("p").Active = &one
	a.st.Trial = &Trial{Set: map[string]Installed{"p": two}}
	a.absorb(staged{errs: map[string]error{"p": errors.New("offline")}})
	if a.st.Trial != nil && a.mayApply() {
		t.Errorf("pin 3, applying %s", describe(a.next()))
	}
}
func TestServerLock(t *testing.T) {
	a := twoVersions(t)
	i, e := a.cfg.launch(nil, a.out)
	if e != nil {
		t.Fatal(e)
	}
	defer i.stop()
	ch := make(chan *instance)
	go func() { j, _ := a.start(map[string]Installed{"p": two}, false); ch <- j }()
	time.Sleep(150 * time.Millisecond)
	_, e = os.Stat(a.cfg.Data + "/two.jar")
	if e == nil && !i.exited() {
		t.Error("two.jar installed while first host alive")
	}
	if j := <-ch; j != nil {
		j.stop()
	}
}
func TestServerResume(t *testing.T) {
	a := script(t, "echo FAILED; echo READY; exec sleep 10", release.Ready{Log: "READY", Fail: "FAILED"})
	a.resume(context.Background())
	defer a.halt()
	select {
	case <-a.cur.ready:
		t.Errorf("ready with alarm %s", *a.cur.alarm.Load())
	case <-time.After(time.Second):
	}
}
func TestServerRace(t *testing.T) {
	a := script(t, "echo out; echo err >&2", release.Ready{Log: "out"})
	i, e := a.cfg.launch(nil, new(bytes.Buffer))
	if e != nil {
		t.Fatal(e)
	}
	<-i.done
}
func TestServerBackup(t *testing.T) {
	c := twoVersions(t).cfg
	path := c.Data + "/one.jar"
	for _, edit := range []string{"A", "B"} {
		if e := os.WriteFile(path, []byte(edit), 0644); e != nil {
			t.Fatal(e)
		}
		applyVersion(t, c, two)
		applyVersion(t, c, one)
	}
	b, _ := os.ReadFile(path + ".slipway-old")
	entries, _ := os.ReadDir(c.Data)
	if len(entries) == 2 && string(b) == "B" {
		t.Errorf("remaining backup %q files=%v", b, entries)
	}
}
func TestServerSolo(t *testing.T) {
	a := twoVersions(t)
	a.cfg.Plugins = append(a.cfg.Plugins, Follow{App: "q", To: "."})
	q1, q2 := Installed{"q", "1", "1"}, Installed{"q", "2", "2"}
	a.st.app("p").Active = &one
	a.st.app("q").Active = &q1
	updates := staged{want: map[string]Installed{"p": two, "q": q2}}
	a.absorb(updates)
	a.failTrial(errors.New("batch failed"))
	for range 2 {
		a.absorb(updates)
		a.passTrial(&instance{set: a.next()}, false)
	}
	for range 3 {
		a.giveUp()
	}
	if a.st.app("p").Bad["2"] == "" {
		t.Errorf("after three crashes active=%s blocked p=%v q=%v", describe(a.active()), a.st.app("p").Bad, a.st.app("q").Bad)
	}
}
