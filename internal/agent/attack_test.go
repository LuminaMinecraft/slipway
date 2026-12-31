package agent

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
