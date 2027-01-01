package agent

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/project"
)

// TestRandomHistories plays long random series of releases and commands against real processes
// and predicts after each step what must be running, what is the way back and what is blocked.
func TestRandomHistories(t *testing.T) {
	t.Parallel()
	for seed := range uint64(5) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			playHistory(t, seed, 22)
		})
	}
}

func playHistory(t *testing.T, seed uint64, steps int) {
	r := rand.New(rand.NewPCG(seed, 7))
	f := setup(t)
	c := f.config(Config{Drain: dur(100 * time.Millisecond), Poll: dur(50 * time.Millisecond)})
	var log []string
	works := map[string]bool{}
	var versions []string
	// The model: what the README promises.
	active, previous, channel := "", "", ""
	blocked := map[string]bool{}

	publish := func(good bool) {
		v := fmt.Sprintf("1.%d.0", len(versions))
		mode := ""
		if !good {
			mode = []string{"exit", "exit-0", "late-exit"}[r.IntN(3)]
		}
		run := appRun()
		run.Ready.Hold = dur(400 * time.Millisecond)
		f.publish("web", v, map[string]string{"mode": mode, "v": v}, run, "stable")
		versions, works[v], channel = append(versions, v), good, v
	}
	// settle works out what the server does about the channel's version.
	settle := func() {
		if channel == active || blocked[channel] {
			return
		}
		if works[channel] {
			previous, active = active, channel
			if blocked[previous] {
				previous = ""
			}
			return
		}
		blocked[channel] = true
	}
	publish(true)
	settle()
	server := f.start(c, nil)

	for i := range steps {
		what := ""
		switch n := r.IntN(10); {
		case n < 3:
			publish(true)
			what = "publish good " + channel
		case n < 5:
			publish(false)
			what = "publish broken " + channel
		case n < 6:
			v := versions[r.IntN(len(versions))]
			if err := project.Promote(t.Context(), f.st, f.signer(), "web", v, []string{"stable"}); err != nil {
				t.Fatal(err)
			}
			channel, what = v, "promote "+v
		case n < 8:
			_, err := Send(c, Request{Action: "rollback"})
			if (err == nil) != (previous != "") {
				t.Fatalf("seed %d: %s\nrollback said %v, but the way back is %q", seed, strings.Join(log, "\n"), err, previous)
			}
			if err == nil {
				blocked[active] = true
				active, previous = previous, ""
			}
			what = "rollback"
		case n < 9:
			v := versions[r.IntN(len(versions))]
			_, err := Send(c, Request{Action: "unblock", Version: v})
			if (err == nil) != blocked[v] {
				t.Fatalf("seed %d: %s\nunblock %s said %v", seed, strings.Join(log, "\n"), v, err)
			}
			delete(blocked, v)
			what = "unblock " + v
		default:
			server.stop()
			if r.IntN(2) == 0 {
				os.Rename(string(f.st), string(f.st)+".gone")
				time.AfterFunc(300*time.Millisecond, func() { os.Rename(string(f.st)+".gone", string(f.st)) })
			}
			server = f.start(c, nil)
			what = "restart"
		}
		settle()
		log = append(log, fmt.Sprintf("%2d %-22s expect active=%s previous=%s blocked=%v", i, what, active, previous, keys(blocked)))
		ok := false
		for end := time.Now().Add(12 * time.Second); !ok && time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
			ok = matches(f, c, active, previous, blocked)
		}
		time.Sleep(150 * time.Millisecond) // and it must stay that way
		if !ok || !matches(f, c, active, previous, blocked) {
			b, _ := os.ReadFile(statePath(c.Dir))
			t.Fatalf("seed %d went wrong:\n%s\nserving %q, state %s", seed, strings.Join(log, "\n"), f.get("/"), b)
		}
	}
}

func matches(f *fixture, c *Config, active, previous string, blocked map[string]bool) bool {
	st, err := LoadState(c.Dir)
	if err != nil {
		return false
	}
	version := func(in *Installed) string {
		if in == nil {
			return ""
		}
		return in.Version
	}
	a := st.app("web")
	return version(a.Active) == active && version(a.Previous) == previous && keys(blocked) == keys(a.Bad) && f.get("/") == active
}

func keys[T any](m map[string]T) string {
	var out []string
	for i := range 100 {
		if v := fmt.Sprintf("1.%d.0", i); func() bool { _, ok := m[v]; return ok }() {
			out = append(out, v)
		}
	}
	return strings.Join(out, " ")
}
