package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/project"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

// The test binary doubles as the app under test. Its behaviour comes from a file in the release.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "test-app" {
		testApp()
		return
	}
	os.Exit(m.Run())
}

func testApp() {
	mode, _ := os.ReadFile(filepath.Join(os.Getenv("RELEASE_DIR"), "mode"))
	if f, err := os.OpenFile(filepath.Join(os.Getenv("DATA_DIR"), "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintln(f, os.Getenv("RELEASE_VERSION"))
		f.Close()
	}
	if jars, _ := filepath.Glob(filepath.Join(os.Getenv("DATA_DIR"), "plugins", "*.jar")); jars != nil {
		for _, j := range jars {
			if b, _ := os.ReadFile(j); string(b) == "bad" {
				os.Exit(9)
			}
		}
	}
	// Its settings: "broken" stops every version, and what a "convert" version made of them stops
	// those that are not.
	conf := filepath.Join(os.Getenv("DATA_DIR"), "app.conf")
	text, _ := os.ReadFile(conf)
	rest, converts := strings.CutPrefix(string(mode), "convert ")
	if strings.Contains(string(text), "broken") || strings.HasPrefix(string(text), "new ") && !converts {
		os.Exit(8)
	}
	if converts {
		mode = []byte(rest)
		if text != nil && !strings.HasPrefix(string(text), "new ") {
			os.WriteFile(conf, append([]byte("new "), text...), 0o600)
		}
	}
	switch string(mode) {
	case "exit":
		os.Exit(3)
	case "complains":
		fmt.Println("[ERROR]: Unable to load plugin shop.jar")
	case "exit-0":
		os.Exit(0)
	case "hang":
		time.Sleep(time.Hour)
	case "crash-1s":
		time.AfterFunc(1200*time.Millisecond, func() { os.Exit(5) })
	case "late-exit":
		time.AfterFunc(300*time.Millisecond, func() { os.Exit(4) })
	}
	go func() {
		b := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(b)
			if strings.Contains(string(b[:n]), "stop") {
				code, _ := strconv.Atoi(os.Getenv("STOP_CODE"))
				os.Exit(code)
			}
			if err != nil {
				return
			}
		}
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			w.(http.Flusher).Flush()
			time.Sleep(1500 * time.Millisecond)
		}
		if r.URL.Path == "/stream" { // 40 lines over two seconds
			for i := range 40 {
				fmt.Fprintf(w, "%d\n", i)
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
			return
		}
		if r.URL.Path == "/die" {
			os.Exit(6)
		}
		if r.URL.Path == "/env" {
			fmt.Fprint(w, strings.Join(os.Environ(), "\n"))
			return
		}
		fmt.Fprint(w, os.Getenv("RELEASE_VERSION"))
	})
	fmt.Println("ready to serve")
	if p := os.Getenv("ADMIN_PORT"); p != "" {
		go http.ListenAndServe("127.0.0.1:"+p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "admin "+os.Getenv("RELEASE_VERSION"))
		}))
	}
	host := "127.0.0.1"
	if string(mode) == "ipv6" {
		host = "[::1]"
	}
	http.ListenAndServe(host+":"+os.Getenv("PORT"), nil)
}

type fixture struct {
	t    *testing.T
	dir  string
	st   store.Dir
	key  ed25519.PrivateKey
	pub  string
	addr string
}

func setup(t *testing.T) *fixture {
	private, public, err := release.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	key, _ := release.ParsePrivate(private)
	port, _ := freePort()
	d := t.TempDir()
	return &fixture{t, d, store.Dir(filepath.Join(d, "store")), key, public, fmt.Sprintf("127.0.0.1:%d", port)}
}

func (f *fixture) signer(old ...string) project.Signer {
	s, err := (&project.Project{OldKeys: old}).Signer(f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func dur(d time.Duration) release.Duration { return release.Duration(d) }

func (f *fixture) publish(app, version string, files map[string]string, run *release.Run, channel string) {
	f.t.Helper()
	src := filepath.Join(f.t.TempDir(), "src")
	os.MkdirAll(src, 0o755)
	p := &project.Project{App: app, Run: run}
	for name, body := range files {
		os.WriteFile(filepath.Join(src, name), []byte(body), 0o644)
		p.Files = append(p.Files, bundle.File{From: name})
	}
	out := filepath.Join(src, "out")
	if _, err := p.Pack(context.Background(), src, version, "", out, false); err != nil {
		f.t.Fatal(err)
	}
	if err := p.Publish(context.Background(), f.st, f.signer(), version, out, []string{channel}); err != nil {
		f.t.Fatal(err)
	}
}

func appRun() *release.Run {
	exe, _ := os.Executable()
	return &release.Run{
		Command: []string{exe, "test-app"},
		Ready:   release.Ready{HTTP: "http://127.0.0.1:${PORT}/", Timeout: dur(2 * time.Second), Hold: dur(500 * time.Millisecond)},
		Stop:    release.Stop{Timeout: dur(2 * time.Second)},
	}
}

func (f *fixture) service(version, mode string) {
	f.t.Helper()
	f.publish("web", version, map[string]string{"mode": mode, "v": version}, appRun(), "stable")
}

func (f *fixture) config(c Config) *Config {
	f.t.Helper()
	c.Dir, c.Store, c.Keys = filepath.Join(f.dir, "server"), "dir:"+string(f.st), []string{f.pub}
	if c.Run == nil && c.Service == nil {
		c.Service = &Follow{App: "web"}
	}
	if c.Listen == nil {
		c.Listen = map[string]string{"PORT": f.addr}
	}
	if c.Poll == 0 {
		c.Poll = dur(100 * time.Millisecond)
	}
	if err := c.prepare(); err != nil {
		f.t.Fatal(err)
	}
	return &c
}

type running struct {
	stop func() int
	done chan struct{}
}

func (f *fixture) start(c *Config, stdin io.Reader) *running {
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{done: make(chan struct{})}
	code := 0
	go func() {
		defer close(r.done)
		var err error
		if code, err = Run(ctx, c, stdin, io.Discard); err != nil {
			f.t.Log("run:", err)
		}
	}()
	r.stop = func() int { cancel(); <-r.done; return code }
	f.t.Cleanup(func() { r.stop() })
	return r
}

func (f *fixture) get(path string) string {
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get("http://" + f.addr + path)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(b)
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if ok() {
			return
		}
	}
	f.t.Fatalf("timed out waiting for: %s", what)
}

func (f *fixture) serves(v string) {
	f.t.Helper()
	f.eventually("version "+v, func() bool { return f.get("/") == v })
}

func (f *fixture) state(c *Config) *State {
	s, err := LoadState(c.Dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) blocked(c *Config, app, v string) {
	f.t.Helper()
	f.eventually(v+" blocked", func() bool { return f.state(c).app(app).Bad[v] != "" })
}

func starts(c *Config, v string) int {
	b, _ := os.ReadFile(filepath.Join(c.Data, "starts"))
	return strings.Count(string(b), v+"\n")
}

func TestLiveUpdatesDropNothing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1.0.0", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1.0.0")

	// Constant traffic from here on. Every single request must succeed.
	var total atomic.Int64
	var mu sync.Mutex
	var failed []string
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-quit:
					return
				// Not faster: every connection occupies the kernel's tracking table for two
				// minutes, and filling it makes the whole machine drop packets.
				case <-time.After(10 * time.Millisecond):
				}
				if got := f.get("/"); strings.HasPrefix(got, "error") || got == "" {
					mu.Lock()
					failed = append(failed, got)
					mu.Unlock()
				}
				total.Add(1)
			}
		}()
	}

	slow := make(chan string, 1)
	go func() { slow <- f.get("/slow") }()
	time.Sleep(100 * time.Millisecond)
	f.service("1.1.0", "")
	f.serves("1.1.0")
	if got := <-slow; got != "1.0.0" {
		t.Errorf("a request in flight during the update got %q", got)
	}
	for _, broken := range [][2]string{{"1.2.0", "exit"}, {"1.3.0", "hang"}, {"1.4.0", "late-exit"}} {
		v, mode := broken[0], broken[1]
		f.service(v, mode)
		f.blocked(c, "web", v)
		time.Sleep(400 * time.Millisecond) // several polls
		if n := starts(c, v); n != 1 {
			t.Errorf("broken %s was started %d times, want 1", v, n)
		}
		if got := f.get("/"); got != "1.1.0" {
			t.Errorf("after broken %s: serving %q", v, got)
		}
	}
	if msg, err := Send(c, Request{Action: "rollback"}); err != nil {
		t.Fatal(msg, err)
	}
	f.serves("1.0.0")
	f.blocked(c, "web", "1.1.0")
	f.service("1.5.0", "")
	f.serves("1.5.0")
	close(quit)
	wg.Wait()
	if len(failed) > 0 {
		t.Errorf("%d of %d requests failed, e.g. %s", len(failed), total.Load(), failed[0])
	}
	t.Logf("%d requests, %d failed", total.Load(), len(failed))
}

func TestExclusiveWaitsForRestart(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := appRun()
	run.Exclusive = true
	f.publish("web", "1", map[string]string{"mode": ""}, run, "stable")
	c := f.config(Config{})
	r := f.start(c, nil)
	f.serves("1")
	f.publish("web", "2", map[string]string{"mode": "", "x": "2"}, run, "stable")
	f.eventually("2 waiting", func() bool { return f.state(c).Trial != nil })
	time.Sleep(300 * time.Millisecond)
	if got := f.get("/"); got != "1" {
		t.Fatalf("an exclusive app was updated without a restart: %s", got)
	}
	r.stop()
	f.start(c, nil)
	f.serves("2")
}

func TestExclusiveAutoFallsBack(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := appRun()
	run.Exclusive = true
	f.publish("web", "1", map[string]string{"mode": ""}, run, "stable")
	c := f.config(Config{Apply: "auto"})
	f.start(c, nil)
	f.serves("1")
	f.publish("web", "2", map[string]string{"mode": "exit"}, run, "stable")
	f.blocked(c, "web", "2")
	f.serves("1") // the proxy holds this request until the old version is back
}

func TestPlugins(t *testing.T) {
	t.Parallel()
	f := setup(t)
	host := appRun()
	c := f.config(Config{Run: host, Apply: "auto", Plugins: []Follow{{App: "shop", To: "plugins"}, {App: "chat", To: "plugins"}}})
	os.MkdirAll(filepath.Join(c.Data, "plugins"), 0o755)
	mine := filepath.Join(c.Data, "plugins", "mine.jar")
	os.WriteFile(mine, []byte("ok"), 0o644)
	jars := func() string {
		m, _ := filepath.Glob(filepath.Join(c.Data, "plugins", "*"))
		for i := range m {
			m[i] = filepath.Base(m[i])
		}
		return strings.Join(m, " ")
	}
	f.publish("shop", "1", map[string]string{"shop-1.jar": "ok"}, nil, "stable")
	f.publish("chat", "1", map[string]string{"chat-1.jar": "ok"}, nil, "stable")
	r := f.start(c, nil)
	f.eventually("both plugins", func() bool { return jars() == "chat-1.jar mine.jar shop-1.jar" && f.get("/") == "" })

	// One good and one broken update at the same time: only the broken one is blocked.
	r.stop()
	f.publish("shop", "2", map[string]string{"shop-2.jar": "ok"}, nil, "stable")
	f.publish("chat", "2", map[string]string{"chat-2.jar": "bad"}, nil, "stable")
	f.start(c, nil)
	f.blocked(c, "chat", "2")
	f.eventually("good update kept, broken one undone", func() bool { return jars() == "chat-1.jar mine.jar shop-2.jar" })
	if f.state(c).app("shop").Bad["2"] != "" {
		t.Error("the good plugin was blamed")
	}

	// A release may not overwrite a file somebody else put there.
	f.publish("shop", "3", map[string]string{"mine.jar": "stolen"}, nil, "stable")
	time.Sleep(500 * time.Millisecond)
	if b, _ := os.ReadFile(mine); string(b) != "ok" {
		t.Error("a file slipway does not own was overwritten")
	}
}

func TestConsoleAndExitCode(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	in, typed := io.Pipe()
	r := f.start(f.config(Config{}), in)
	f.serves("1")
	io.WriteString(typed, "stop\n")
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("typing stop did not stop the app and slipway")
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("SLIPWAY_TOKEN", "super-secret-token")
	f := setup(t)
	run := appRun()
	run.Env = map[string]string{"GREETING": "from-release", "PLACE": "${DATA_DIR}/x"}
	f.publish("web", "1", map[string]string{"mode": ""}, run, "stable")
	c := f.config(Config{Env: map[string]string{"GREETING": "from-server"}})
	f.start(c, nil)
	f.serves("1")
	env := f.get("/env")
	if strings.Contains(env, "super-secret-token") {
		t.Error("the store token leaked into the app")
	}
	if !strings.Contains(env, "GREETING=from-server") || !strings.Contains(env, "PLACE="+c.Data+"/x") {
		t.Error("environment is wrong:", env)
	}
}

func TestKilledDuringTrialIsCaught(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	r := f.start(c, nil)
	f.serves("1")
	r.stop()
	f.service("2", "")
	// Pretend slipway kept dying in the middle of starting version 2.
	st := f.state(c)
	in, _, err := c.stageOne(context.Background(), st, c.Service)
	if err != nil {
		t.Fatal(err)
	}
	st.Trial = &Trial{Set: map[string]Installed{"web": *in}, Attempts: maxAttempts}
	st.save(c.Dir)
	f.start(c, nil)
	f.serves("1")
	f.blocked(c, "web", "2")
}

func TestOnlyOneSlipway(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	if _, err := Run(context.Background(), c, nil, io.Discard); err != ErrLocked {
		t.Fatalf("second slipway: %v", err)
	}
}

func TestStageRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := setup(t)
	f.service("1", "")
	oldPointer, _ := f.st.Pointer(ctx, "web", "stable")
	f.service("2", "")
	c := f.config(Config{})
	st := &State{Apps: map[string]*AppState{}}
	in, seq, err := c.stageOne(ctx, st, c.Service)
	if err != nil || in.Version != "2" {
		t.Fatal(in, err)
	}
	st.app("web").Seq["stable"] = seq
	os.RemoveAll(filepath.Join(c.Dir, "releases"))
	refuse := func(name, want string) {
		t.Helper()
		if in, _, err := c.stageOne(ctx, st, c.Service); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, %v", name, in, err)
		}
	}

	newPointer, _ := f.st.Pointer(ctx, "web", "stable")
	pointerFile := filepath.Join(string(f.st), "web/channels/stable.json")
	os.WriteFile(pointerFile, oldPointer, 0o644)
	refuse("replayed pointer", "back in time")
	os.WriteFile(pointerFile, newPointer, 0o644)

	archives, _ := filepath.Glob(filepath.Join(string(f.st), "web/releases/2/*.tar.gz"))
	good, _ := os.ReadFile(archives[0])
	os.WriteFile(archives[0], append(bytes.Clone(good[:len(good)-1]), good[len(good)-1]^1), 0o644)
	refuse("tampered archive", "signed hash")
	os.WriteFile(archives[0], append(bytes.Clone(good), 0), 0o644)
	refuse("oversized archive", "signed hash")
	os.WriteFile(archives[0], good, 0o644)

	other := setup(t)
	manifest := filepath.Join(string(f.st), "web/releases/2/manifest.json")
	signed, _ := os.ReadFile(manifest)
	var m release.Manifest
	release.Open(release.KindManifest, signed, c.keys, &m)
	forged, _ := release.Seal(release.KindManifest, m, other.key)
	os.WriteFile(manifest, forged, 0o644)
	refuse("untrusted signature", "trusted key")
	os.WriteFile(manifest, newPointer, 0o644)
	refuse("pointer passed off as manifest", "trusted key")
	os.WriteFile(manifest, signed, 0o644)

	// Going back on purpose is a new signed pointer, so it is allowed.
	if err := project.Promote(ctx, f.st, f.signer(), "web", "1", []string{"stable"}); err != nil {
		t.Fatal(err)
	}
	if in, _, err := c.stageOne(ctx, st, c.Service); err != nil || in.Version != "1" {
		t.Errorf("deliberate move back to 1: %v %v", in, err)
	}
}

func TestProxyProtocol(t *testing.T) {
	t.Parallel()
	app, _ := net.Listen("tcp", "127.0.0.1:0")
	defer app.Close()
	got := make(chan string, 1)
	go func() {
		c, _ := app.Accept()
		b := make([]byte, 200)
		n, _ := c.Read(b)
		got <- string(b[:n])
		c.Close()
	}()
	p, err := newProxy("127.0.0.1:0", true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.ln.Close()
	p.swap(app.Addr().String(), nil)
	c, _ := net.Dial("tcp", p.ln.Addr().String())
	defer c.Close()
	want := fmt.Sprintf("PROXY TCP4 127.0.0.1 127.0.0.1 %d %d\r\n", c.LocalAddr().(*net.TCPAddr).Port, p.ln.Addr().(*net.TCPAddr).Port)
	if g := <-got; g != want {
		t.Errorf("got %q want %q", g, want)
	}
}

func TestConfigRejects(t *testing.T) {
	t.Parallel()
	_, pub, _ := release.NewKey()
	for name, body := range map[string]string{
		"unknown field": `{"dir":"x","tokn":1}`,
		"no keys":       `{"dir":"x","store":"dir:/x","service":{"app":"a"}}`,
		"both":          `{"dir":"x","store":"dir:/x","keys":["` + pub + `"],"service":{"app":"a"},"run":{"command":["x"]}}`,
		"escape":        `{"dir":"x","store":"dir:/x","keys":["` + pub + `"],"service":{"app":"a"},"plugins":[{"app":"b","to":"../x"}]}`,
	} {
		path := filepath.Join(t.TempDir(), "c.json")
		os.WriteFile(path, []byte(body), 0o644)
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestOnlyVersionIsNeverGivenUp(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	c := f.config(Config{})
	st := &State{Apps: map[string]*AppState{}}
	in, _, err := c.stageOne(context.Background(), st, c.Service)
	if err != nil {
		t.Fatal(err)
	}
	st.Trial = &Trial{Set: map[string]Installed{"web": *in}, Attempts: maxAttempts}
	st.save(c.Dir)
	f.start(c, nil)
	f.serves("1")
}

func TestConfigFromEnvironment(t *testing.T) {
	_, pub, _ := release.NewKey()
	t.Setenv("MY_KEY", pub)
	t.Setenv("MY_PORT", "8123")
	path := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(path, []byte(`{"dir":"x","store":"dir:/x","keys":["${MY_KEY}"],"service":{"app":"web"},"listen":{"PORT":":${MY_PORT}"}}`), 0o644)
	c, err := LoadConfig(path)
	if err != nil || c.Listen["PORT"] != ":8123" {
		t.Errorf("%+v %v", c, err)
	}
	os.WriteFile(path, []byte(`{"dir":"x","store":"${NOT_SET}","keys":["${MY_KEY}"],"service":{"app":"web"}}`), 0o644)
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "NOT_SET") {
		t.Errorf("a missing variable went unnoticed: %v", err)
	}
}

func TestOutputThatMeansFailure(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := appRun()
	run.Ready.Fail = "Unable to load plugin"
	f.publish("web", "1", map[string]string{"mode": ""}, run, "stable")
	c := f.config(Config{})
	f.start(c, nil)
	f.serves("1")
	f.publish("web", "2", map[string]string{"mode": "complains"}, run, "stable")
	f.blocked(c, "web", "2")
	if why := f.state(c).app("web").Bad["2"]; !strings.Contains(why, "shop.jar") {
		t.Errorf("the reason does not show the line: %s", why)
	}
	if got := f.get("/"); got != "1" {
		t.Errorf("serving %q", got)
	}
}
