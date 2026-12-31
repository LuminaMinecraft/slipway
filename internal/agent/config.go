// Package agent runs on the server: it keeps an app on the version its channel points to, and
// never leaves it on a version that does not work.
package agent

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

// Follow names a released app and the channel to track.
type Follow struct {
	App     string `json:"app"`
	Channel string `json:"channel,omitempty"` // default "stable"
	Store   string `json:"store,omitempty"`   // default: the config's store
	Pin     string `json:"pin,omitempty"`     // stay on exactly this version
	To      string `json:"to,omitempty"`      // plugins only: folder inside the data directory
}

// Config is the server's own configuration.
type Config struct {
	Dir   string   `json:"dir"`            // where slipway keeps releases and state
	Data  string   `json:"data,omitempty"` // the app's own files; default <dir>/data
	Store string   `json:"store"`
	Keys  []string `json:"keys"` // public keys whose signatures are accepted

	Service *Follow      `json:"service,omitempty"` // the released app to run, or
	Run     *release.Run `json:"run,omitempty"`     // a program installed by other means that loads Plugins
	Plugins []Follow     `json:"plugins,omitempty"`

	// Listen maps an environment variable to a public address, e.g. {"PORT": ":8080"}. slipway
	// owns the address and gives each copy of the app a private port, which is what makes an
	// update without downtime possible.
	Listen        map[string]string `json:"listen,omitempty"`
	ProxyProtocol bool              `json:"proxyProtocol,omitempty"` // tell the app the real client IP
	Drain         release.Duration  `json:"drain,omitempty"`         // default 30s

	// Apply decides what to do when an update needs a restart: "restart" (default) waits for the
	// next one, "auto" restarts right away. Updates that need no downtime are always immediate.
	Apply   string            `json:"apply,omitempty"`
	Poll    release.Duration  `json:"poll,omitempty"`    // default 1m
	Restart string            `json:"restart,omitempty"` // on-failure (default), always, never
	Env     map[string]string `json:"env,omitempty"`

	keys   []ed25519.PublicKey
	stores map[string]store.Reader
	hook   string

	hasToken bool
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := errors.Join(c.expand(), c.prepare()); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// expand fills in ${NAME} from the environment, so that a panel or a container platform can set
// these values. run and env are expanded later, when the app's own variables are known.
func (c *Config) expand() error {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	fields := []*string{&c.Dir, &c.Data, &c.Store}
	for i := range c.Keys {
		fields = append(fields, &c.Keys[i])
	}
	for _, f := range c.follows() {
		fields = append(fields, &f.App, &f.Channel, &f.Store, &f.Pin, &f.To)
	}
	var err error
	for _, f := range fields {
		if *f, err = expand(*f, env); err != nil {
			return err
		}
	}
	for name, addr := range c.Listen {
		if c.Listen[name], err = expand(addr, env); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) prepare() (err error) {
	if c.Dir == "" {
		return errors.New("dir is required")
	}
	if c.Dir, err = filepath.Abs(c.Dir); err != nil {
		return err
	}
	if c.Data == "" {
		c.Data = filepath.Join(c.Dir, "data")
	}
	if c.Data, err = filepath.Abs(c.Data); err != nil {
		return err
	}
	if (c.Service == nil) == (c.Run == nil) {
		return errors.New("set exactly one of service or run")
	}
	if c.Run != nil {
		if err := c.Run.Validate(); err != nil {
			return err
		}
		if len(c.Plugins) == 0 {
			return errors.New("run without plugins leaves nothing to update")
		}
	}
	for name := range c.Listen {
		if !envName.MatchString(name) {
			return fmt.Errorf("listen: %q is not an environment variable name", name)
		}
	}
	if !oneOf(c.Apply, "", "auto", "restart") {
		return fmt.Errorf("apply must be auto or restart, got %q", c.Apply)
	}
	if !oneOf(c.Restart, "", "on-failure", "always", "never") {
		return fmt.Errorf("restart must be on-failure, always or never, got %q", c.Restart)
	}
	if len(c.Keys) == 0 {
		return errors.New("keys is empty: add the public key printed by slipway keygen")
	}
	for _, k := range c.Keys {
		pub, err := release.ParsePublic(k)
		if err != nil {
			return fmt.Errorf("keys: %w", err)
		}
		c.keys = append(c.keys, pub)
	}
	token, err := Secret("SLIPWAY_TOKEN")
	if err != nil {
		return err
	}
	c.hasToken = token != ""
	if c.hook, err = Secret("SLIPWAY_WEBHOOK"); err != nil {
		return err
	}
	c.stores = map[string]store.Reader{}
	seen := map[string]bool{}
	for i, f := range c.follows() {
		if f.Channel == "" {
			f.Channel = "stable"
		}
		if f.Store == "" {
			f.Store = c.Store
		}
		if err := errors.Join(release.CheckApp(f.App), release.CheckChannel(f.Channel)); err != nil {
			return err
		}
		if seen[f.App] {
			return fmt.Errorf("%s is listed twice", f.App)
		}
		seen[f.App] = true
		if plugin := c.Service == nil || i > 0; plugin && !filepath.IsLocal(f.To) {
			return fmt.Errorf("plugin %s: \"to\" must be a folder inside the data directory", f.App)
		}
		if c.stores[f.Store] == nil {
			if c.stores[f.Store], err = store.Open(f.Store, token); err != nil {
				return err
			}
		}
	}
	return nil
}

// follows lists everything to keep up to date, the service first.
func (c *Config) follows() (out []*Follow) {
	if c.Service != nil {
		out = append(out, c.Service)
	}
	for i := range c.Plugins {
		out = append(out, &c.Plugins[i])
	}
	return out
}

func oneOf(s string, options ...string) bool {
	for _, o := range options {
		if s == o {
			return true
		}
	}
	return false
}

// Secret reads NAME, or the file named by NAME_FILE.
func Secret(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return strings.TrimSpace(v), nil
	}
	path := os.Getenv(name + "_FILE")
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func (c *Config) poll() time.Duration { return c.Poll.Or(time.Minute) }
