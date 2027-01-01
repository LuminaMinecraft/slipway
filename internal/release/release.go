// Package release defines what a release is: a signed manifest describing files, how to start
// them and how to tell that they work. It knows nothing about programming languages.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"time"
)

const Schema = 1

// AnyTarget marks an artifact that runs on every platform (plain JS, a JAR, Python source).
const AnyTarget = "any"

var (
	appRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,99}$`)
	channelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	fileRe    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,254}$`)
	shaRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	targetRe  = regexp.MustCompile(`^(any|[a-z0-9]+/[a-z0-9]+)$`)
	labelRe   = regexp.MustCompile(`^\d+(?:\.\d+)*-([A-Za-z]+)`)
)

// Duration is a time.Duration written as "30s" in JSON.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string such as \"30s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("duration %q is negative", s)
	}
	*d = Duration(v)
	return nil
}

// Or returns d, or def when d is unset.
func (d Duration) Or(def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return time.Duration(d)
}

// Ready says how to tell that a started release works. Every check that is set must pass within
// Timeout, and the process must then stay alive for Hold.
type Ready struct {
	HTTP string   `json:"http,omitempty"` // URL that must answer 2xx or 3xx
	TCP  string   `json:"tcp,omitempty"`  // host:port that must accept a connection
	Log  string   `json:"log,omitempty"`  // regular expression matched against output lines
	Exec []string `json:"exec,omitempty"` // command that must exit 0
	// Fail is a regular expression for output that means failure, even if the program carries on.
	// Game servers do that: they skip a broken plugin and report that they are done.
	Fail    string   `json:"fail,omitempty"`
	Timeout Duration `json:"timeout,omitempty"`
	Hold    Duration `json:"hold,omitempty"`
}

// Stop says how to shut a release down cleanly before it is killed.
type Stop struct {
	Stdin   string   `json:"stdin,omitempty"`  // line typed into the process, e.g. "stop"
	Signal  string   `json:"signal,omitempty"` // default SIGTERM
	Timeout Duration `json:"timeout,omitempty"`
}

// Run is everything needed to start a release.
type Run struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"` // defaults; the server's own values win
	Cwd     string            `json:"cwd,omitempty"` // "release" (default) or "data"
	// Exclusive means two copies must never run at once, for example because both would write
	// the same world or database file. Such an app is restarted instead of swapped live.
	Exclusive bool  `json:"exclusive,omitempty"`
	Ready     Ready `json:"ready"`
	// Settings are files in the data directory that a new version may convert. slipway puts them
	// back if it undoes the update.
	Settings []string `json:"settings,omitempty"`
	Stop     Stop     `json:"stop"`
}

var signals = map[string]syscall.Signal{
	"": syscall.SIGTERM, "SIGTERM": syscall.SIGTERM, "SIGINT": syscall.SIGINT,
	"SIGQUIT": syscall.SIGQUIT, "SIGHUP": syscall.SIGHUP,
}

func (s Stop) Sig() syscall.Signal { return signals[s.Signal] }

func (r Run) Validate() error {
	if len(r.Command) == 0 || r.Command[0] == "" {
		return errors.New("run.command is empty")
	}
	if r.Cwd != "" && r.Cwd != "release" && r.Cwd != "data" {
		return fmt.Errorf("run.cwd must be \"release\" or \"data\", got %q", r.Cwd)
	}
	if _, err := regexp.Compile(r.Ready.Log); err != nil {
		return fmt.Errorf("run.ready.log: %w", err)
	}
	if _, err := regexp.Compile(r.Ready.Fail); err != nil {
		return fmt.Errorf("run.ready.fail: %w", err)
	}
	for _, p := range r.Settings {
		if !filepath.IsLocal(p) || filepath.Clean(p) == "." {
			return fmt.Errorf("run.settings: %q must be a file inside the data directory", p)
		}
	}
	if _, ok := signals[r.Stop.Signal]; !ok {
		return fmt.Errorf("run.stop.signal %q is not supported", r.Stop.Signal)
	}
	return nil
}

// Artifact is one archive for one platform.
type Artifact struct {
	Target   string `json:"target"` // "linux/amd64" or "any"
	File     string `json:"file"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Unpacked int64  `json:"unpacked"` // total bytes after extraction, enforced as a limit
}

func (a Artifact) Validate() error {
	switch {
	case !targetRe.MatchString(a.Target):
		return fmt.Errorf("invalid target %q", a.Target)
	case !fileRe.MatchString(a.File):
		return fmt.Errorf("invalid artifact file name %q", a.File)
	case !shaRe.MatchString(a.SHA256):
		return fmt.Errorf("artifact %s has no valid sha256", a.File)
	case a.Size <= 0 || a.Unpacked < 0:
		return fmt.Errorf("artifact %s has an invalid size", a.File)
	}
	return nil
}

// Manifest describes one immutable version.
type Manifest struct {
	Schema    int        `json:"schema"`
	App       string     `json:"app"`
	Version   string     `json:"version"`
	Commit    string     `json:"commit,omitempty"`
	Created   time.Time  `json:"created"`
	Run       *Run       `json:"run,omitempty"` // nil for files that another program loads
	Artifacts []Artifact `json:"artifacts"`
}

func (m Manifest) Validate() error {
	if m.Schema != Schema {
		return fmt.Errorf("manifest schema %d is not supported (want %d)", m.Schema, Schema)
	}
	if err := errors.Join(CheckApp(m.App), CheckVersion(m.Version)); err != nil {
		return err
	}
	if m.Run != nil {
		if err := m.Run.Validate(); err != nil {
			return err
		}
	}
	if len(m.Artifacts) == 0 {
		return errors.New("manifest has no artifacts")
	}
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if err := a.Validate(); err != nil {
			return err
		}
		if seen[a.Target] {
			return fmt.Errorf("manifest has two artifacts for %s", a.Target)
		}
		seen[a.Target] = true
	}
	return nil
}

// For picks the artifact for a target, preferring an exact match over "any".
func (m Manifest) For(target string) (Artifact, error) {
	var portable *Artifact
	for i, a := range m.Artifacts {
		if a.Target == target {
			return a, nil
		}
		if a.Target == AnyTarget {
			portable = &m.Artifacts[i]
		}
	}
	if portable != nil {
		return *portable, nil
	}
	return Artifact{}, fmt.Errorf("%s %s has no build for %s", m.App, m.Version, target)
}

// Pointer says which version a channel is on. Seq only ever grows, so an old pointer cannot be
// replayed, while a deliberate move back to an older version is just a new, signed pointer.
type Pointer struct {
	Schema   int    `json:"schema"`
	App      string `json:"app"`
	Channel  string `json:"channel"`
	Version  string `json:"version"`
	Manifest string `json:"manifest"` // sha256 of the manifest payload
	Seq      int64  `json:"seq"`
}

func (p Pointer) Validate() error {
	if p.Schema != Schema {
		return fmt.Errorf("pointer schema %d is not supported (want %d)", p.Schema, Schema)
	}
	if !shaRe.MatchString(p.Manifest) || p.Seq <= 0 {
		return errors.New("pointer is incomplete")
	}
	return errors.Join(CheckApp(p.App), CheckVersion(p.Version), CheckChannel(p.Channel))
}

func CheckApp(s string) error     { return check(appRe, "app name", s) }
func CheckVersion(s string) error { return check(versionRe, "version", s) }
func CheckChannel(s string) error { return check(channelRe, "channel", s) }

func check(re *regexp.Regexp, what, s string) error {
	if !re.MatchString(s) {
		return fmt.Errorf("invalid %s %q", what, s)
	}
	return nil
}

// ChannelFor guesses the channel from a version: 1.4.0-rc.1 is "rc", 1.4.0 is "stable". It
// returns "" for a pre-release without a name, such as 1.4.0-1, which must not reach "stable".
func ChannelFor(version string) string {
	if m := labelRe.FindStringSubmatch(version); m != nil {
		if c := lower(m[1]); CheckChannel(c) == nil {
			return c
		}
	}
	if m := semverRe.FindStringSubmatch(version); m != nil && m[4] != "" {
		return ""
	}
	return "stable"
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// HostTarget is the platform this binary runs on.
func HostTarget() string { return runtime.GOOS + "/" + runtime.GOARCH }
