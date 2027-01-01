package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// instance is one running copy of the app together with the exact releases it was started from.
type instance struct {
	set   map[string]Installed
	run   release.Run // with variables filled in
	ports map[string]string
	env   []string
	dir   string

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	started time.Time
	logged  atomic.Bool            // ready.log has matched
	alarm   atomic.Pointer[string] // the first line that matched ready.fail
	done    chan struct{}          // closed once the process has ended
	code    int
	settled atomic.Bool   // nobody waits for ready.log or ready.fail any more
	ready   chan struct{} // closed by watchReady
}

var varRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expand fills in ${NAME}. An unknown name is an error: a typo must not become an empty string.
func expand(s string, env map[string]string) (string, error) {
	var missing []string
	out := varRe.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := env[name]
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if missing != nil {
		return "", fmt.Errorf("%q needs %s, which is not set on this server", s, strings.Join(missing, ", "))
	}
	return out, nil
}

// launch starts the program described by set. Each copy gets its own private ports.
func (c *Config) launch(set map[string]Installed, out io.Writer) (*instance, error) {
	return c.launchAfter(set, out, func() error { return nil })
}

// launchAfter runs prepare once it is certain that no earlier copy is left, and before starting
// the new one. Files that the program loads may only be changed at that moment.
func (c *Config) launchAfter(set map[string]Installed, out io.Writer, prepare func() error) (*instance, error) {
	i := &instance{set: set, ports: map[string]string{}, done: make(chan struct{}), ready: make(chan struct{})}
	home := c.Data
	if c.Service != nil {
		in := set[c.Service.App]
		m, err := c.manifest(in)
		if err != nil {
			return nil, err
		}
		i.run, home = *m.Run, c.files(in)
	} else {
		i.run = *c.Run
	}

	env := map[string]string{}
	for k, v := range i.run.Env {
		env[k] = v
	}
	for _, kv := range os.Environ() {
		// slipway's own credentials are none of the app's business.
		if k, v, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "SLIPWAY_") {
			env[k] = v
		}
	}
	for k, v := range c.Env {
		env[k] = v
	}
	env["RELEASE_DIR"], env["DATA_DIR"] = home, c.Data
	if c.Service != nil {
		env["RELEASE_VERSION"] = set[c.Service.App].Version
	}
	for name := range c.Listen {
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		env[name] = strconv.Itoa(port)
		i.ports[name] = "127.0.0.1:" + env[name]
	}
	base := make(map[string]string, len(env))
	for k, v := range env {
		base[k] = v
	}
	for k := range i.run.Env { // only values written for slipway are expanded
		if err := expandInto(env, k, base); err != nil {
			return nil, err
		}
	}
	for k := range c.Env {
		if err := expandInto(env, k, base); err != nil {
			return nil, err
		}
	}
	list := func(in []string) (out []string, err error) {
		for _, s := range in {
			if s, err = expand(s, env); err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	}
	var err error
	if i.run.Command, err = list(i.run.Command); err != nil {
		return nil, err
	}
	if i.run.Ready.Exec, err = list(i.run.Ready.Exec); err != nil {
		return nil, err
	}
	if i.run.Ready.HTTP, err = expand(i.run.Ready.HTTP, env); err != nil {
		return nil, err
	}
	if i.run.Ready.TCP, err = expand(i.run.Ready.TCP, env); err != nil {
		return nil, err
	}
	if err := c.checkProbe(i.run.Ready); err != nil {
		return nil, err
	}
	for k, v := range env {
		i.env = append(i.env, k+"="+v)
	}
	if i.dir = home; i.run.Cwd == "data" {
		i.dir = c.Data
	}

	i.cmd = i.command(context.Background(), home, i.run.Command)
	i.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so helpers it starts can be stopped too
	dieWithParent(i.cmd.SysProcAttr, i.run.Stop.Sig())
	i.cmd.WaitDelay = 5 * time.Second
	i.cmd.Stdout, i.cmd.Stderr = out, out
	if r := i.run.Ready; r.Log != "" || r.Fail != "" {
		ready, fail := regexp.MustCompile(r.Log), regexp.MustCompile(r.Fail)
		see := func(line []byte) (done bool) {
			if r.Fail != "" && fail.Match(line) {
				text := strings.TrimSpace(string(line[:min(len(line), 300)]))
				i.alarm.CompareAndSwap(nil, &text)
			}
			if r.Log != "" && ready.Match(line) {
				i.logged.Store(true)
			}
			// Later lines matter only while the start is being judged.
			return i.settled.Load() || r.Fail == "" && i.logged.Load()
		}
		both := &lockedWriter{w: out}
		i.cmd.Stdout = &watcher{w: both, see: see}
		i.cmd.Stderr = &watcher{w: both, see: see}
	}
	if i.stdin, err = i.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	held, err := c.lockApp(c.alone(i.run.Exclusive), i.run.Stop.Timeout.Or(30*time.Second))
	if err != nil {
		return nil, err
	}
	defer held.Close() // the app keeps its own copy
	if err := prepare(); err != nil {
		return nil, err
	}
	i.cmd.ExtraFiles = []*os.File{held}
	started := make(chan error)
	go func() {
		// Linux ties dieWithParent to the thread that starts the app, so that thread must live
		// exactly as long as the app does.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := i.cmd.Start()
		i.started = time.Now()
		started <- err
		if err != nil {
			return
		}
		err = i.cmd.Wait()
		i.signal(syscall.SIGKILL) // whatever it left behind
		i.code = i.cmd.ProcessState.ExitCode()
		if err != nil && i.code == 0 {
			i.code = 1
		}
		close(i.done)
	}()
	if err := <-started; errors.Is(err, exec.ErrNotFound) {
		return nil, fmt.Errorf("%w; install it on this server, then run slipway unblock", err)
	} else if err != nil {
		return nil, err
	}
	recordApp(held, i.cmd.Process.Pid)
	return i, nil
}

// checkProbe refuses a readiness check on a public address. slipway itself answers there, on
// behalf of the OLD copy, so a broken release would look healthy.
func (c *Config) checkProbe(r release.Ready) error {
	target := r.TCP
	if r.HTTP != "" {
		u, err := url.Parse(r.HTTP)
		if err != nil {
			return err
		}
		target = u.Host
	}
	for _, target := range []string{target, r.TCP} {
		host, port, err := net.SplitHostPort(target)
		if ip := net.ParseIP(host); err != nil || host != "localhost" && host != "" && (ip == nil || !ip.IsLoopback() && !ip.IsUnspecified()) {
			continue
		}
		for name, addr := range c.Listen {
			if _, public, _ := net.SplitHostPort(addr); public == port {
				return fmt.Errorf("the ready check uses public port %s; write ${%s} instead so it reaches the new copy", port, name)
			}
		}
	}
	return nil
}

func expandInto(env map[string]string, k string, base map[string]string) error {
	v, err := expand(base[k], base)
	env[k] = v
	return err
}

// command resolves "./tool" and "bin/tool" inside the release and plain names through PATH.
func (i *instance) command(ctx context.Context, home string, argv []string) *exec.Cmd {
	name := argv[0]
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		name = filepath.Join(home, name)
	}
	c := exec.CommandContext(ctx, name, argv[1:]...)
	c.Dir, c.Env = i.dir, i.env
	return c
}

func (i *instance) signal(s syscall.Signal) { _ = syscall.Kill(-i.cmd.Process.Pid, s) }

func (i *instance) exited() bool {
	select {
	case <-i.done:
		return true
	default:
		return false
	}
}

// stop asks politely, then insists.
func (i *instance) stop() {
	if i.exited() {
		return
	}
	grace := i.run.Stop.Timeout.Or(30 * time.Second)
	if line := i.run.Stop.Stdin; line != "" {
		go io.WriteString(i.stdin, line+"\n") // may block if the app never reads
		if i.waitExit(grace) {
			return
		}
		grace = 5 * time.Second
	}
	i.signal(i.run.Stop.Sig())
	if !i.waitExit(grace) {
		i.signal(syscall.SIGKILL)
		<-i.done
	}
}

func (i *instance) waitExit(d time.Duration) bool {
	select {
	case <-i.done:
		return true
	case <-time.After(d):
		return false
	}
}

// await returns nil once the app is ready and has then survived the hold time.
func (i *instance) await(ctx context.Context) error {
	defer i.settled.Store(true)
	timeout := i.run.Ready.Timeout.Or(60 * time.Second)
	deadline := time.After(timeout)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		err := i.check(ctx)
		if i.exited() {
			return fmt.Errorf("exited with code %d before it was ready", i.code)
		}
		if line := i.alarm.Load(); line != nil {
			return fmt.Errorf("it said: %s", *line)
		}
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-i.done:
		case <-deadline:
			if errors.Is(err, syscall.ECONNREFUSED) {
				err = fmt.Errorf("%w (does the app listen on the port it is given in its environment?)", err)
			}
			return fmt.Errorf("not ready after %s: %w", timeout, err)
		case <-tick.C:
		}
	}
	survived := time.After(i.run.Ready.Hold.Or(5 * time.Second))
	for {
		if line := i.alarm.Load(); line != nil {
			return fmt.Errorf("it said: %s", *line)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-i.done:
			return fmt.Errorf("became ready, then exited with code %d", i.code)
		case <-survived:
			if line := i.alarm.Load(); line != nil {
				return fmt.Errorf("it said: %s", *line)
			}
			return nil
		case <-tick.C:
		}
	}
}

// watchReady keeps checking, for as long as it takes, and closes ready on success. Output that
// means failure ends it; the main loop then decides what to do.
func (i *instance) watchReady(ctx context.Context) {
	for {
		err := i.check(ctx)
		if i.alarm.Load() != nil {
			return
		}
		if err == nil && !i.exited() {
			i.settled.Store(true)
			close(i.ready)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-i.done:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

var probe = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true, DialContext: dialApp},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (i *instance) check(ctx context.Context) error {
	r := i.run.Ready
	if r.Log != "" && !i.logged.Load() {
		return fmt.Errorf("no output line matches %q", r.Log)
	}
	if r.TCP != "" {
		c, err := dialApp(ctx, "tcp", r.TCP)
		if err != nil {
			return err
		}
		c.Close()
	}
	if r.HTTP != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.HTTP, nil)
		if err != nil {
			return err
		}
		resp, err := probe.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 399 {
			return fmt.Errorf("%s answered HTTP %d", r.HTTP, resp.StatusCode)
		}
	}
	if len(r.Exec) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if out, err := i.command(ctx, i.dir, r.Exec).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", r.Exec[0], err, bytes.TrimSpace(out[:min(len(out), 200)]))
		}
	}
	return nil
}

// lockedWriter lets stdout and stderr share one destination.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// watcher passes output through and shows each line to see, until that returns true.
type watcher struct {
	w    io.Writer
	see  func(line []byte) bool
	done bool
	line []byte
}

func (w *watcher) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if w.done {
		return n, err
	}
	w.line = append(w.line, p...)
	for {
		k := bytes.IndexByte(w.line, '\n')
		if k < 0 {
			break
		}
		if w.see(w.line[:k]) {
			w.done, w.line = true, nil
			return n, err
		}
		w.line = w.line[k+1:]
	}
	if len(w.line) > 64<<10 {
		w.line = nil
	}
	return n, err
}

// console forwards what is typed into slipway to whichever copy of the app is current, so a
// panel's console and stop command keep working.
type console struct {
	mu    sync.Mutex
	to    io.Writer
	early []byte // typed while no app was running, e.g. "stop" during a download
	typed []byte // the last of what the current app was sent
}

// stopped reports whether a person ended the app: it was typed to and exited cleanly, or it
// received its stop command, after which some programs exit with an odd code.
func (c *console) stopped(i *instance) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	line := i.run.Stop.Stdin
	return i.code == 0 && len(c.typed) > 0 || line != "" && bytes.Contains(append([]byte("\n"), c.typed...), []byte("\n"+line+"\n"))
}

func (c *console) remember(b []byte) {
	c.typed = append(c.typed, b...)
	c.typed = c.typed[max(0, len(c.typed)-4096):]
}

func (c *console) attach(i *instance) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i == nil {
		c.to = nil
		return
	}
	if c.to != i.stdin {
		c.typed = nil
	}
	c.to = i.stdin
	if len(c.early) > 0 {
		c.remember(c.early)
		go c.to.Write(c.early) // may block if the app never reads
		c.early = nil
	}
}

func (c *console) forward(in io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			c.mu.Lock()
			to := c.to
			if to == nil && len(c.early)+n <= len(buf) {
				c.early = append(c.early, buf[:n]...)
			} else if to != nil {
				c.remember(bytes.ReplaceAll(buf[:n], []byte("\r"), nil))
			}
			c.mu.Unlock()
			if to != nil {
				to.Write(buf[:n])
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				time.Sleep(time.Second)
			}
			return
		}
	}
}
