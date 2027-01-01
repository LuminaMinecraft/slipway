package agent

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Request is a command for a running slipway, handed over as a file. Anyone who can write to
// the directory already controls the app, so it needs no further authentication.
type Request struct {
	Action  string `json:"action"` // rollback, unblock or check
	App     string `json:"app,omitempty"`
	Version string `json:"version,omitempty"`
	ID      string `json:"id,omitempty"` // matches an answer to its request
}

func requestPath(dir string) string { return filepath.Join(dir, "request.json") }
func answerPath(dir string) string  { return filepath.Join(dir, "answer.json") }

// apply changes the state; the main loop does the rest.
func (r Request) apply(c *Config, st *State) (string, error) {
	if r.Action == "check" {
		return "checking for updates now", nil
	}
	follows := c.follows()
	if r.App == "" {
		if len(follows) > 1 {
			return "", errors.New("several apps are followed here: add -app")
		}
		r.App = follows[0].App
	}
	known := false
	for _, f := range follows {
		known = known || f.App == r.App
	}
	if !known {
		return "", fmt.Errorf("%s is not followed here", r.App)
	}
	app := st.app(r.App)
	switch r.Action {
	case "rollback":
		if app.Previous == nil {
			return "", fmt.Errorf("%s has no earlier version to go back to", r.App)
		}
		trial := &Trial{Set: map[string]Installed{r.App: *app.Previous}, Force: true}
		if st.Trial != nil {
			trial.Settings = st.Trial.Settings // slipway died in the middle of that one
		}
		st.Trial = trial
		return fmt.Sprintf("rolling back %s from %s to %s", r.App, app.Active.Version, app.Previous.Version), nil
	case "unblock":
		if _, ok := app.Bad[r.Version]; !ok {
			return "", fmt.Errorf("%s %s is not blocked", r.App, r.Version)
		}
		delete(app.Bad, r.Version)
		delete(app.Chances, r.Version)
		return fmt.Sprintf("%s %s may be tried again", r.App, r.Version), nil
	}
	return "", fmt.Errorf("unknown request %q", r.Action)
}

type answer struct {
	ID      string `json:"id"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

func (a *agent) serveRequest() {
	b, err := os.ReadFile(requestPath(a.cfg.Dir))
	if err != nil {
		return
	}
	var r Request
	var ans answer
	if err = json.Unmarshal(b, &r); err == nil {
		ans.Message, err = r.apply(a.cfg, a.st)
	}
	ans.ID = r.ID
	if err != nil {
		ans.Error = err.Error()
	} else {
		a.log.Print(ans.Message)
		a.save()
		a.checkNow = true
	}
	os.Remove(requestPath(a.cfg.Dir))
	_ = writeJSON(answerPath(a.cfg.Dir), ans)
}

// Send delivers a request to the running slipway, or applies it to the saved state if none runs.
func Send(c *Config, r Request) (string, error) {
	if _, err := os.Stat(statePath(c.Dir)); err != nil {
		return "", fmt.Errorf("slipway has not run in %s yet", c.Dir)
	}
	if lk, err := tryLock(c.Dir, os.O_CREATE); err == nil {
		defer lk.Close()
		st, err := LoadState(c.Dir)
		if err != nil {
			return "", err
		}
		msg, err := r.apply(c, st)
		if err != nil {
			return "", err
		}
		return msg + " (at the next start: slipway is not running)", st.save(c.Dir)
	} else if !errors.Is(err, ErrLocked) {
		return "", err
	}
	r.ID = rand.Text()
	if err := writeJSON(requestPath(c.Dir), r); err != nil {
		return "", err
	}
	for range 600 {
		if b, err := os.ReadFile(answerPath(c.Dir)); err == nil {
			var ans answer
			if err := json.Unmarshal(b, &ans); err != nil || ans.ID != r.ID {
				time.Sleep(200 * time.Millisecond)
				continue
			}
			if ans.Error != "" {
				return "", errors.New(ans.Error)
			}
			return ans.Message, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "", errors.New("the running slipway did not answer; it is probably still trying a release")
}

// Status describes the directory in plain text.
func Status(c *Config) (string, error) {
	st, err := LoadState(c.Dir)
	if err != nil {
		return "", err
	}
	out := "slipway is running\n"
	if !inUse(c.Dir) {
		out = "slipway is NOT running\n"
	}
	for _, f := range c.follows() {
		a := st.app(f.App)
		line := func(name string, in *Installed) {
			if in != nil {
				out += fmt.Sprintf("  %-9s %s\n", name, in.Version)
			}
		}
		out += fmt.Sprintf("%s (channel %s)\n", f.App, f.Channel)
		if f.Pin != "" {
			out += fmt.Sprintf("  %-9s %s\n", "pinned", f.Pin)
		}
		line("active", a.Active)
		line("previous", a.Previous)
		if st.Trial != nil {
			if in, ok := st.Trial.Set[f.App]; ok {
				line("waiting", &in)
			}
		}
		for v, why := range a.Bad {
			if st.excusable(f.App, v) {
				why += "; it gets another chance once the version before it works again"
			}
			out += fmt.Sprintf("  %-9s %s (%s)\n", "blocked", v, why)
		}
	}
	return out, nil
}
