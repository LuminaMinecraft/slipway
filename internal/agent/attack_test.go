package agent

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// Passes its checks, then dies a little later, every time.
func TestCrashAfterChecksGoesBack(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	f.service("2", "crash-1s")
	f.serves("2")
	f.blocked(c, "web", "2")
	f.serves("1")
}

// A readiness URL aimed at the public address is answered by the OLD copy.
func TestReadyCheckCannotHitOldCopy(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	run := appRun()
	run.Ready.HTTP = "http://" + f.addr + "/"
	f.publish("web", "2", map[string]string{"mode": "hang"}, run, "stable")
	f.blocked(c, "web", "2")
	if got := f.get("/"); got != "1" {
		t.Errorf("serving %q", got)
	}
}

// Real clients reuse connections, unlike the ones in TestLiveUpdatesDropNothing.
func TestKeepAliveClients(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{Drain: dur(time.Second)})
	f.start(c, nil)
	f.serves("1")
	var ok, bad atomic.Int64
	var sample atomic.Value
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
			for {
				select {
				case <-quit:
					return
				case <-time.After(10 * time.Millisecond):
				}
				resp, err := cl.Get("http://" + f.addr + "/")
				if err == nil {
					_, err = io.ReadAll(resp.Body)
					resp.Body.Close()
				}
				if err != nil {
					bad.Add(1)
					sample.Store(err.Error())
				} else {
					ok.Add(1)
				}
			}
		}()
	}
	for _, v := range []string{"2", "3", "4"} {
		f.service(v, "")
		f.serves(v)
		time.Sleep(1200 * time.Millisecond)
	}
	close(quit)
	wg.Wait()
	t.Logf("keep-alive: %d ok, %d failed", ok.Load(), bad.Load())
	if bad.Load() > 0 {
		t.Errorf("%d failed, e.g. %v", bad.Load(), sample.Load())
	}
}

// "sudo slipway status" before the first start must not lock out the service's own user.
func TestStatusLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	f := setup(t)
	c := f.config(Config{})
	if _, err := Status(c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Dir); err == nil {
		t.Error("status created the server directory")
	}
	os.MkdirAll(c.Dir, 0o755)
	os.WriteFile(filepath.Join(c.Dir, "lock"), nil, 0o444) // as if owned by root
	lk, err := lock(c.Dir)
	if err != nil {
		t.Fatal("cannot start:", err)
	}
	lk.Close()
}

func TestShutdownIsPromptWhileDraining(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{Drain: dur(20 * time.Second)})
	r := f.start(c, nil)
	f.serves("1")
	cl := http.Client{} // its idle connection keeps the old copy draining
	resp, err := cl.Get("http://" + f.addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	f.service("2", "")
	f.serves("2")
	begin := time.Now()
	r.stop()
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("stopping took %s", d)
	}
}

// The running copy dies while its replacement is still being checked.
func TestOldCopyDiesDuringTrial(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	run := appRun()
	run.Ready.Hold = dur(2 * time.Second)
	f.publish("web", "2", map[string]string{"mode": ""}, run, "stable")
	f.eventually("trial of 2", func() bool { return starts(c, "2") == 1 })
	f.get("/die")
	if got := f.get("/"); got != "2" { // held until the new copy takes over
		t.Errorf("a visitor in the gap got %q", got)
	}
}

// The tests below reproduce findings from an independent review.

// script runs a shell script as a plugin host, without any release behind it.
func script(t *testing.T, body string, ready release.Ready) *agent {
	c := &Config{Dir: t.TempDir(), Data: t.TempDir(), Plugins: []Follow{{App: "p", To: "."}},
		Run: &release.Run{Command: []string{"sh", "-c", body}, Ready: ready, Stop: release.Stop{Timeout: dur(500 * time.Millisecond)}}}
	s, _ := LoadState(c.Dir)
	return &agent{cfg: c, st: s, out: io.Discard, log: log.New(io.Discard, "", 0), lastErr: map[string]string{}}
}

func put(t *testing.T, c *Config, in Installed, name, body string) {
	os.MkdirAll(c.files(in), 0o755)
	writeJSON(filepath.Join(c.home(in), "release.json"), release.Manifest{App: in.App, Version: in.Version})
	if err := os.WriteFile(filepath.Join(c.files(in), name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An app that ignores the stop signal outlives a killed slipway. The next one must end it.
func TestLeftoverCopyIsEndedFirst(t *testing.T) {
	t.Parallel()
	a := script(t, "trap '' TERM; echo $$ >> pids; exec sleep 30", release.Ready{})
	a.cfg.Run.Cwd = "data"
	pids := func() []string {
		b, _ := os.ReadFile(filepath.Join(a.cfg.Data, "pids"))
		return strings.Fields(string(b))
	}
	first, err := a.cfg.launch(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for len(pids()) < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	second, err := a.cfg.launch(nil, io.Discard) // what a new slipway would do
	if err != nil {
		t.Fatal(err)
	}
	defer second.signal(syscall.SIGKILL)
	if !first.waitExit(time.Second) {
		first.signal(syscall.SIGKILL)
		t.Error("two exclusive copies were running")
	}
}

func TestForeignFilesSurvive(t *testing.T) {
	t.Parallel()
	c := script(t, "", release.Ready{}).cfg
	in := Installed{App: "p", Version: "1", ID: "id"}
	put(t, c, in, "a.jar", "new")
	if err := c.checkConflicts(in, "."); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(c.Data, "a.jar") // appears after the check, before the restart
	os.WriteFile(mine, []byte("mine"), 0o644)
	if err := c.syncPlugins(map[string]Installed{"p": in}, t.Logf); err == nil {
		t.Error("no conflict was reported")
	}
	if b, _ := os.ReadFile(mine); string(b) != "mine" {
		t.Errorf("a file slipway does not own became %q", b)
	}
	os.Remove(mine)
	if err := c.syncPlugins(map[string]Installed{"p": in}, t.Logf); err != nil {
		t.Errorf("after tidying up: %v", err)
	}
}

func TestFailedRollbackIsNoWayBack(t *testing.T) {
	t.Parallel()
	a := script(t, "", release.Ready{})
	s := a.st.app("p")
	s.Active, s.Previous = &Installed{"p", "2", "two"}, &Installed{"p", "1", "one"}
	a.st.Probation = &Probation{Apps: []string{"p"}, Since: time.Now(), Crashes: 2}
	if _, err := (Request{Action: "rollback"}).apply(a.cfg, a.st); err != nil {
		t.Fatal(err)
	}
	a.failTrial(errors.New("not ready"))
	a.giveUp()
	if s.Active.Version != "2" {
		t.Error("a version that had just failed was made active")
	}
}

func TestUnreadyAppGetsNoVisitors(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := appRun()
	run.Ready = release.Ready{Exec: []string{"test", "!", "-e", "${DATA_DIR}/db-down"}, Timeout: dur(time.Second), Hold: dur(200 * time.Millisecond)}
	f.publish("web", "1", map[string]string{"mode": ""}, run, "stable")
	c := f.config(Config{})
	r := f.start(c, nil)
	f.serves("1")
	r.stop()
	down := filepath.Join(c.Data, "db-down")
	os.WriteFile(down, nil, 0o644)
	st := f.state(c)
	st.Probation = nil // long after the update
	st.save(c.Dir)
	f.start(c, nil)
	f.eventually("open port", func() bool {
		conn, err := net.Dial("tcp", f.addr)
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
	answer := make(chan string, 1)
	go func() { answer <- f.get("/") }()
	select {
	case got := <-answer:
		t.Fatalf("an app that is not ready answered a visitor: %q", got)
	case <-time.After(2 * time.Second):
	}
	os.Remove(down)
	if got := <-answer; got != "1" {
		t.Errorf("the held visitor got %q", got)
	}
}

func TestSoloEndsWithTheBatch(t *testing.T) {
	t.Parallel()
	a := script(t, "", release.Ready{})
	a.cur = &instance{}
	a.st.Solo = map[string]string{"p": "1"}
	a.st.app("p").Bad["1"] = "failed"
	a.absorb(staged{errs: map[string]error{"p": errors.New("blocked")}})
	a.absorb(staged{want: map[string]Installed{"p": {"p", "2", "two"}}})
	if a.st.Trial == nil || a.mayApply() {
		t.Error("a later release would restart a host that should wait")
	}
}

func TestHalfClosedConnectionStillDelivers(t *testing.T) {
	t.Parallel()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	p, _ := newProxy("127.0.0.1:0", false)
	defer p.ln.Close()
	gone := make(chan struct{})
	p.swap(ln.Addr().String(), gone)
	c, _ := net.Dial("tcp", p.ln.Addr().String())
	defer c.Close()
	s, _ := ln.Accept()
	defer s.Close()
	s.SetDeadline(time.Now().Add(14 * time.Second))
	s.(*net.TCPConn).CloseWrite()
	io.ReadAll(c)
	time.Sleep(11 * time.Second)
	c.Write([]byte("x"))
	c.(*net.TCPConn).CloseWrite()
	if b, err := io.ReadAll(s); string(b) != "x" {
		t.Errorf("late data was lost: %q %v", b, err)
	}
}

// A panel's stop button must work while the first download is still going, and pressing it says
// nothing about the release.
func TestStopTypedBeforeTheAppRuns(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*release.Run){
		"clean exit":          func(*release.Run) {},
		"odd exit after stop": func(r *release.Run) { r.Stop.Stdin, r.Env = "stop", map[string]string{"STOP_CODE": "7"} },
	} {
		f := setup(t)
		r := appRun()
		run(r)
		f.publish("web", "1", map[string]string{"mode": ""}, r, "stable")
		c := f.config(Config{})
		proc := f.start(c, strings.NewReader("stop\n"))
		select {
		case <-proc.done:
		case <-time.After(8 * time.Second):
			t.Errorf("%s: an early stop was lost", name)
		}
		if why := f.state(c).app("web").Bad["1"]; why != "" {
			t.Errorf("%s: the release was blamed: %s", name, why)
		}
		proc.stop()
		f.start(c, nil)
		f.serves("1")
	}
}

// A release that ends by itself is broken, however politely it does so.
func TestCleanExitDuringTrialIsAFailure(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	f.service("2", "exit-0")
	f.blocked(c, "web", "2")
	f.serves("1")
}

func TestFlushTree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for i := range 2000 { // about the size of a small node_modules
		p := filepath.Join(dir, fmt.Sprint(i%100), fmt.Sprint(i))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, make([]byte, 3000), 0o644)
	}
	os.Symlink("nowhere", filepath.Join(dir, "dangling"))
	begin := time.Now()
	if err := flushTree(dir); err != nil {
		t.Fatal(err)
	}
	t.Logf("2000 files flushed in %s", time.Since(begin).Round(time.Millisecond))
	if err := flush([]string{filepath.Join(dir, "missing")}); err == nil {
		t.Error("a failed flush was not reported")
	}
}

func TestServerChangesToPluginFilesSurvive(t *testing.T) {
	t.Parallel()
	c := script(t, "", release.Ready{}).cfg
	version := func(id string, files map[string]string) {
		t.Helper()
		in := Installed{App: "p", Version: id, ID: id}
		for name, body := range files {
			put(t, c, in, name, body)
		}
		if err := c.syncPlugins(map[string]Installed{"p": in}, t.Logf); err != nil {
			t.Fatal(err)
		}
	}
	is := func(name, want string) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(c.Data, name)); string(b) != want {
			t.Errorf("%s is %q, want %q", name, b, want)
		}
	}
	edit := func(name, body string) { os.WriteFile(filepath.Join(c.Data, name), []byte(body), 0o644) }

	version("1", map[string]string{"p.jar": "jar\x001", "same.yml": "a: 1", "both.yml": "b: 1", "untouched.yml": "c: 1", "gone.yml": "d: 1"})
	edit("p.jar", "patched\x00")
	edit("same.yml", "a: mine")
	edit("both.yml", "b: mine")
	edit("gone.yml", "d: mine")
	version("2", map[string]string{"p.jar": "jar\x002", "same.yml": "a: 1", "both.yml": "b: 2", "untouched.yml": "c: 2"})
	is("p.jar", "jar\x002")
	is("p.jar.slipway-old", "patched\x00")
	is("same.yml", "a: mine")
	is("both.yml", "b: mine")
	is("both.yml.slipway-new", "b: 2")
	is("untouched.yml", "c: 2")
	is("gone.yml", "")
	is("gone.yml.slipway-old", "d: mine")

	version("2", map[string]string{}) // a plain restart changes nothing
	version("3", map[string]string{"p.jar": "jar\x002", "same.yml": "a: 1", "both.yml": "b: 2", "untouched.yml": "c: 3"})
	is("both.yml", "b: mine")
	is("same.yml", "a: mine")
	is("untouched.yml", "c: 3")
}

func TestLockSurvivesAShortOverlap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { old.Close() })
	lk, err := lock(dir)
	if err != nil {
		t.Fatal("a quick restart was refused:", err)
	}
	lk.Close()
}
