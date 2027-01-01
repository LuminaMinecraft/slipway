package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// withSettings publishes an app that must not run twice and has its settings in app.conf.
func (f *fixture) withSettings(version, mode string) {
	f.t.Helper()
	run := appRun()
	run.Exclusive, run.Settings = true, []string{"app.conf", "missing.conf"}
	f.publish("web", version, map[string]string{"mode": mode, "v": version}, run, "stable")
}

func write(t *testing.T, c *Config, text string) {
	t.Helper()
	os.MkdirAll(c.Data, 0o755)
	if err := os.WriteFile(filepath.Join(c.Data, "app.conf"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func conf(c *Config, suffix string) string {
	b, _ := os.ReadFile(filepath.Join(c.Data, "app.conf"+suffix))
	return string(b)
}

// A person breaks the settings while an update waits, shortly after another update. Nothing
// starts any more, which is nobody's fault but theirs.
func TestMistakeInTheSettingsIsNotBlamedOnTheUpdate(t *testing.T) {
	t.Parallel()
	f := setup(t)
	c := f.config(Config{})
	write(t, c, "fine")
	f.withSettings("1", "")
	r := f.start(c, nil)
	f.serves("1")
	r.stop()
	f.withSettings("2", "")
	r = f.start(c, nil)
	f.serves("2")
	r.stop()
	f.withSettings("3", "")
	write(t, c, "broken")
	r = f.start(c, nil)
	f.blocked(c, "web", "3")
	f.eventually("version 2 in use again after 1 did not help", func() bool {
		s := f.state(c).app("web")
		return starts(c, "1") > 1 && s.Active.Version == "2" && s.Previous != nil && s.Previous.Version == "1" && s.Bad["2"] == ""
	})
	if text, _ := Status(c); !strings.Contains(text, "another chance") {
		t.Errorf("status does not mention the other chance: %s", text)
	}
	write(t, c, "fine")
	f.serves("2")
	f.eventually("3 waiting for a restart", func() bool {
		st := f.state(c)
		return st.Trial != nil && st.Trial.Set["web"].Version == "3" && len(st.app("web").Bad) == 0
	})
	r.stop()
	f.start(c, nil)
	f.serves("3")
	if got := conf(c, ""); got != "fine" {
		t.Errorf("the corrected settings are now %q", got)
	}
}

// The release is broken, and the version before it has trouble each time as well.
func TestChancesRunOut(t *testing.T) {
	t.Parallel()
	a := script(t, "", release.Ready{})
	s := a.st.app("p")
	s.Active = &Installed{"p", "1", "one"}
	for try := 1; try <= maxChances+1; try++ {
		if s.Bad["2"] != "" {
			t.Fatalf("no try number %d", try)
		}
		a.st.Trial = &Trial{Set: map[string]Installed{"p": two}}
		a.failTrial(errors.New("not ready"))
		a.fallbackFailed()
		a.works()
	}
	if s.Bad["2"] == "" {
		t.Error("a broken release is tried forever")
	}
	a.st.Trial = &Trial{Set: map[string]Installed{"p": {"p", "3", "three"}}}
	a.failTrial(errors.New("not ready"))
	a.works()
	if s.Bad["3"] == "" || a.st.Doubt != nil {
		t.Error("a release stays blocked if the version before it works")
	}
}

// Version 2 converts the settings and then fails, in different ways.
func TestSettingsComeBackAfterAFailedUpdate(t *testing.T) {
	for mode, what := range map[string]string{"convert exit": "never starts", "convert late-exit": "ends while it is checked", "convert crash-1s": "crashes later"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.config(Config{Apply: "auto"})
			write(t, c, "fine")
			f.withSettings("1", "")
			f.start(c, nil)
			f.serves("1")
			f.withSettings("2", mode)
			f.blocked(c, "web", "2")
			f.serves("1")
			if got := conf(c, ""); got != "fine" {
				t.Errorf("the settings are %q", got)
			}
			if got := conf(c, ".slipway-old"); got != "new fine" {
				t.Errorf("what the update made of them is %q", got)
			}
			info, err := os.Stat(filepath.Join(c.Data, "app.conf"))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("mode %v, %v", info.Mode(), err)
			}
		})
	}
}

func TestSettingsAndRollbackByHand(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(map[bool]string{false: "untouched", true: "edited since"}[edited], func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c := f.config(Config{Apply: "auto"})
			write(t, c, "fine")
			f.withSettings("1", "")
			f.start(c, nil)
			f.serves("1")
			f.withSettings("2", "convert ")
			f.serves("2")
			if got := conf(c, ""); got != "new fine" {
				t.Fatalf("version 2 did not convert the settings: %q", got)
			}
			if edited {
				write(t, c, "edited")
			}
			if _, err := Send(c, Request{Action: "rollback"}); err != nil {
				t.Fatal(err)
			}
			f.serves("1")
			now, beside := "fine", "new fine"
			if edited { // never thrown away
				now, beside = "edited", "fine"
			}
			if got := conf(c, ""); got != now {
				t.Errorf("the settings are %q, want %q", got, now)
			}
			if got := conf(c, ".slipway-old"); got != beside {
				t.Errorf("beside them is %q, want %q", got, beside)
			}
		})
	}
}

// slipway is killed after the new version has converted the settings.
func TestSettingsSurviveAKill(t *testing.T) {
	t.Parallel()
	f := setup(t)
	c := f.config(Config{})
	write(t, c, "fine")
	f.withSettings("1", "")
	r := f.start(c, nil)
	f.serves("1")
	r.stop()
	st := f.state(c)
	a := &agent{cfg: c, st: st}
	f.withSettings("2", "convert hang")
	in, _, err := c.stageOne(t.Context(), st, c.Service)
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]Installed{"web": *in}
	st.Trial = &Trial{Set: set, Attempts: 1, Settings: a.keepSettings(set)}
	st.save(c.Dir)
	write(t, c, "new fine")
	c.prune(st) // must not delete the copy
	r = f.start(c, nil)
	f.eventually("2 is being tried", func() bool { return starts(c, "2") == 1 })
	time.Sleep(100 * time.Millisecond)
	r.stop() // in the middle of it
	if got := conf(c, ""); got != "fine" {
		t.Errorf("after stopping slipway the settings are %q", got)
	}
	f.start(c, nil)
	f.blocked(c, "web", "2")
	f.serves("1")
	f.eventually("no copy left", func() bool {
		left, _ := filepath.Glob(c.keptPath("*"))
		return len(left) <= 1 // the one from before version 1
	})
}

func TestOnlyPlainFilesAreKept(t *testing.T) {
	t.Parallel()
	a := script(t, "", release.Ready{})
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("x"), 0o600)
	os.Symlink(outside, filepath.Join(a.cfg.Data, "link"))
	os.Mkdir(filepath.Join(a.cfg.Data, "folder"), 0o755)
	write(t, a.cfg, "fine")
	a.cfg.Run.Settings = []string{"link", "folder", "./app.conf"}
	k := a.keepSettings(nil)
	if len(k.Files) != 1 || k.Files["app.conf"].Sum == "" {
		t.Errorf("kept %v", k.Files)
	}
	write(t, a.cfg, "changed")
	os.WriteFile(a.cfg.keptPath(k.Files["app.conf"].Sum), []byte("damaged"), 0o600)
	a.putBack(k, true)
	if got := conf(a.cfg, ""); got != "changed" {
		t.Errorf("a damaged copy was put back: %q", got)
	}
	for _, bad := range []string{"", ".", "../x", "/etc/passwd", "a/../.."} {
		if (release.Run{Command: []string{"x"}, Settings: []string{bad}}).Validate() == nil {
			t.Errorf("settings %q were accepted", bad)
		}
	}
}
