package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// Found by the review before v0.1.0-rc.3.
func TestPluginListRecovery(t *testing.T) {
	for _, mode := range []string{"legacy", "missing", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			c := script(t, "", release.Ready{}).cfg
			a, b := Installed{"p", "1", "1"}, Installed{"p", "2", "2"}
			put(t, c, a, "config.yml", "one")
			put(t, c, b, "config.yml", "two")
			sync := func(i Installed) {
				if e := c.syncPlugins(map[string]Installed{"p": i}, t.Logf); e != nil {
					t.Fatal(e)
				}
			}
			sync(a)
			p := filepath.Join(c.Data, "config.yml")
			m, _ := c.loadOwned()
			o := m["config.yml"]
			want := "mine"
			switch mode {
			case "legacy":
				o.Sum = ""
				m["config.yml"] = o
				c.saveOwned(m)
				os.WriteFile(p, []byte(want), 0644)
				sync(b)
			case "missing":
				os.Remove(c.ownedPath())
				os.WriteFile(p, []byte(want), 0644)
				sync(b)
			case "rollback":
				// Killed after placing the file of version 2 and before finishing the list.
				o.ID = ""
				o.Pending, _, _ = sumFile(os.DirFS(c.files(b)), "config.yml")
				m["config.yml"] = o
				c.saveOwned(m)
				os.WriteFile(p, []byte("two"), 0644)
				sync(a)
				want = "one"
			}
			got, _ := os.ReadFile(p)
			if string(got) != want {
				t.Errorf("got %q want %q", got, want)
			}
		})
	}
}
func TestMissingStateUsesBackup(t *testing.T) {
	d := t.TempDir()
	s := &State{Apps: map[string]*AppState{}}
	s.app("web").Bad["2"] = "exit"
	if e := s.save(d); e != nil {
		t.Fatal(e)
	}
	os.Remove(statePath(d))
	r, e := LoadState(d)
	if e != nil || r.app("web").Bad["2"] != "exit" {
		t.Error("lost block", e)
	}
}
func TestFailureAtTheLastMoment(t *testing.T) {
	a := script(t, "sleep .05; echo FAILED >&2; sleep 1", release.Ready{Fail: "FAILED", Hold: dur(150 * time.Millisecond)})
	i, e := a.cfg.launch(nil, a.out)
	if e != nil {
		t.Fatal(e)
	}
	defer i.stop()
	if e = i.await(context.Background()); e == nil {
		t.Errorf("accepted, alarm=%v", *i.alarm.Load())
	}
}
