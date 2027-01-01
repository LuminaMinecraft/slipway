package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// maxAttempts is how often a trial may be cut short by slipway's own death before the release
// is held responsible.
const maxAttempts = 3

type agent struct {
	cfg *Config
	st  *State
	log *log.Logger
	out io.Writer

	console console
	proxies map[string]*proxy

	cur      *instance       // the copy that serves traffic, nil while nothing runs
	draining chan struct{}   // closed when the previous copy is gone, nil if there is none
	quit     context.Context // done once slipway is stopping, which cuts draining short
	routed   bool            // cur is ready and receives visitors
	overdue  time.Time       // when an unready cur is worth reporting, zero once reported
	crashes  int
	retryAt  time.Time

	staging  chan staged // non-nil while a check is in flight
	checkNow bool
	lastErr  map[string]string
}

// Run keeps the app running and up to date until ctx is cancelled or the app stops for good.
// It returns the exit code to pass on.
func Run(ctx context.Context, cfg *Config, stdin io.Reader, out io.Writer) (int, error) {
	lk, err := lock(cfg.Dir)
	if err != nil {
		return 1, err
	}
	defer lk.Close()
	if err := os.MkdirAll(cfg.Data, 0o755); err != nil {
		return 1, err
	}
	st, damaged := LoadState(cfg.Dir)
	if errors.Is(damaged, os.ErrPermission) {
		return 1, damaged
	}
	if damaged != nil {
		// Starting over loses the way back and the list of blocked versions, but the app runs.
		_ = os.Rename(statePath(cfg.Dir), statePath(cfg.Dir)+".damaged")
		st = &State{Apps: map[string]*AppState{}}
	}
	a := &agent{
		cfg: cfg, st: st, out: out, proxies: map[string]*proxy{}, lastErr: map[string]string{},
		log: log.New(os.Stderr, "slipway: ", log.LstdFlags|log.Lmsgprefix),
	}
	if damaged != nil {
		a.log.Printf("%v; starting over as a new server", damaged)
		a.notify("%v; starting over as a new server", damaged)
	}
	quit, stopping := context.WithCancel(ctx)
	defer stopping()
	a.quit = quit
	os.Remove(requestPath(cfg.Dir))
	for name, addr := range cfg.Listen {
		p, err := newProxy(addr, cfg.ProxyProtocol)
		if err != nil {
			return 1, err
		}
		defer p.ln.Close()
		a.proxies[name] = p
	}
	if stdin != nil {
		go a.console.forward(stdin)
	}
	if t := st.Trial; t != nil && t.Attempts >= maxAttempts {
		// Perhaps the release takes the whole machine down. But without a version to go back
		// to, giving up would only guarantee that nothing ever runs.
		if a.runnable() {
			a.failTrial(fmt.Errorf("slipway itself was killed %d times while starting it", maxAttempts))
		} else {
			t.Attempts = 0
		}
	}
	a.boot(ctx)
	code, err := a.loop(ctx)
	stopping()
	for _, p := range a.proxies {
		p.ln.Close()
	}
	if a.cur != nil {
		a.log.Print("stopping")
		a.cur.stop()
	}
	a.waitDrain()
	return code, err
}

// boot looks for updates before the first start. If the store is slow, a working version starts
// anyway; the check simply happens again later.
func (a *agent) boot(ctx context.Context) {
	if a.runnable() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	a.absorb(a.cfg.stage(ctx, a.st.clone(), true))
	a.cfg.prune(a.st)
}

func (a *agent) loop(ctx context.Context) (int, error) {
	// A little spread keeps a fleet that was restarted together from asking in the same second.
	poll := time.NewTicker(a.cfg.poll() + rand.N(a.cfg.poll()/10+1))
	defer poll.Stop()
	requests := time.NewTicker(500 * time.Millisecond)
	defer requests.Stop()
	for ctx.Err() == nil {
		switch {
		case a.st.Trial != nil && a.mayApply() && (a.cur == nil || a.drained()):
			if code, final := a.try(ctx); final {
				return code, nil
			}
			continue
		case a.cur == nil && a.runnable() && !time.Now().Before(a.retryAt):
			if a.resume(ctx); a.cur == nil && a.cfg.Restart == "never" {
				return 1, errors.New("the app could not be started")
			}
			continue
		}
		if a.checkNow && a.staging == nil {
			a.check(ctx)
		}
		var exited, ready <-chan struct{}
		if a.cur != nil {
			if exited = a.cur.done; !a.routed {
				ready = a.cur.ready
			}
		}
		select {
		case <-ctx.Done():
		case <-ready:
			a.route(a.cur)
			a.routed = true
			a.log.Printf("running %s", describe(a.cur.set))
			a.works()
		case <-exited:
			if code, final := a.ended(); final {
				return code, nil
			}
		case res := <-a.staging:
			a.staging = nil
			a.absorb(res)
			a.tidy()
		case <-poll.C:
			a.checkNow = true
		case <-requests.C:
			a.serveRequest()
			if a.cur != nil && !a.routed {
				if line := a.cur.alarm.Load(); line != nil {
					a.complained(*line)
				} else if !a.overdue.IsZero() && time.Now().After(a.overdue) {
					a.late()
				}
			}
		}
	}
	return 0, nil
}

func (a *agent) check(ctx context.Context) {
	a.checkNow = false
	ch, st := make(chan staged, 1), a.st.clone()
	a.staging = ch
	repair := a.cur == nil // never replace files under a running app
	go func() { ch <- a.cfg.stage(ctx, st, repair) }()
}

// runnable reports whether there is a proven version to start.
func (a *agent) runnable() bool {
	return a.cfg.Service == nil || a.st.app(a.cfg.Service.App).Active != nil
}

func (a *agent) active() map[string]Installed {
	set := map[string]Installed{}
	for _, f := range a.cfg.follows() {
		if in := a.st.app(f.App).Active; in != nil {
			set[f.App] = *in
		}
	}
	return set
}

// absorb turns the result of an update check into a trial.
func (a *agent) absorb(res staged) {
	for app, seqs := range res.seq {
		for ch, n := range seqs {
			a.st.app(app).Seq[ch] = max(n, a.st.app(app).Seq[ch])
		}
	}
	for _, f := range a.cfg.follows() {
		msg := ""
		if err := res.errs[f.App]; err != nil {
			msg = err.Error()
		}
		if msg != a.lastErr[f.App] && msg != "" {
			a.log.Printf("%s: no update: %s", f.App, msg)
		}
		a.lastErr[f.App] = msg
	}
	old := a.st.Trial
	if old != nil && old.Force {
		a.save()
		return
	}
	// The check ran in the background, so drop what has since been proven or blocked, and keep
	// what was already waiting if its app could not be checked this time.
	set, solo := map[string]Installed{}, false
	for _, f := range a.cfg.follows() {
		in, ok := res.want[f.App]
		if !ok && old != nil && res.errs[f.App] != nil {
			in, ok = old.Set[f.App]
			ok = ok && (f.Pin == "" || f.Pin == in.Version) // the pin may be newer than the trial
		}
		st := a.st.app(f.App)
		if !ok || st.Bad[in.Version] != "" || st.Active != nil && st.Active.ID == in.ID {
			continue
		}
		set[f.App] = in
	}
	for _, f := range a.cfg.follows() { // finish what a failed batch left over first
		if in, ok := set[f.App]; ok && !solo && a.st.Solo[f.App] == in.Version {
			set, solo = map[string]Installed{f.App: in}, true
		}
	}
	if !solo {
		a.st.Solo = nil
	}
	_, hasService := set[a.serviceName()]
	switch {
	case len(set) == 0, !a.runnable() && !hasService:
		a.undoSettings(old) // in case slipway died in the middle of it
		a.st.Trial = nil
	case old == nil || describe(old.Set) != describe(set):
		a.st.Trial = &Trial{Set: set, Solo: solo}
		if old != nil {
			a.st.Trial.Settings = old.Settings
		}
		if a.cur != nil && !a.mayApply() {
			a.log.Printf("%s is verified and waits for the next restart", describe(set))
			a.notify("%s is ready and will be used after the next restart", describe(set))
		}
	}
	a.save()
}

func (a *agent) serviceName() string {
	if a.cfg.Service == nil {
		return ""
	}
	return a.cfg.Service.App
}

func (a *agent) next() map[string]Installed {
	set := a.active()
	for app, in := range a.st.Trial.Set {
		set[app] = in
	}
	return set
}

// live reports whether the trial can start beside the current copy, without downtime.
func (a *agent) live() bool {
	if a.cur == nil || a.cur.exited() || len(a.cfg.Listen) == 0 || len(a.cfg.Plugins) > 0 || a.cur.run.Exclusive {
		return false
	}
	m, err := a.cfg.manifest(a.next()[a.serviceName()])
	return err == nil && !m.Run.Exclusive
}

func (a *agent) mayApply() bool {
	return a.cur == nil || a.cfg.Apply == "auto" || a.st.Trial.Force || a.st.Trial.Solo || a.live()
}

// try starts the trial and keeps it only if it proves itself. final means that a person stopped
// the app meanwhile, so slipway should stop too.
func (a *agent) try(ctx context.Context) (code int, final bool) {
	a.waitDrain()
	t, set, live := a.st.Trial, a.next(), a.live()
	for _, p := range a.cfg.Plugins { // before stopping anything
		if in, ok := t.Set[p.App]; ok {
			if err := a.cfg.checkConflicts(in, p.To); err != nil {
				a.setAside(err)
				return 0, false
			}
		}
	}
	for app := range t.Set {
		delete(a.st.Solo, app)
	}
	t.Attempts++
	if !a.save() {
		// Without a record of the attempt a bad release could not be caught after a crash.
		a.st.Trial = nil
		return 0, false
	}
	a.log.Printf("trying %s", describe(t.Set))
	if !live {
		a.halt()
	}
	// Only now that the old copy has ended, because it may save its settings when it stops.
	if t.Settings == nil {
		t.Settings = a.keepSettings(set)
		a.save()
	}
	a.settingsFor(set)
	covered := a.cover(live)
	inst, err := a.start(set, live)
	if err == nil {
		err = inst.await(ctx)
	}
	covered()
	if ctx.Err() != nil { // we were asked to stop, which says nothing about the release
		if inst != nil {
			inst.stop()
		}
		a.undoSettings(t)
		t.Attempts = 0
		a.save()
		return 0, false
	}
	if err != nil && inst != nil && !live && inst.exited() && a.console.stopped(inst) {
		a.console.attach(nil)
		a.undoSettings(t)
		t.Attempts = 0 // it never got the chance to prove itself
		a.save()
		a.log.Printf("the app was stopped by hand while %s was starting", describe(t.Set))
		return inst.code, a.cfg.Restart != "always"
	}
	if err != nil {
		if inst != nil {
			inst.stop()
		}
		if conflict := (*conflictError)(nil); errors.As(err, &conflict) {
			a.setAside(err)
			return 0, false
		}
		a.failTrial(err)
		return 0, false
	}
	a.passTrial(inst, live)
	return 0, false
}

// setAside drops a trial without blaming the release. The regular check picks it up again once
// the problem on this server is gone.
func (a *agent) setAside(err error) {
	a.log.Printf("%s cannot be used yet: %v", describe(a.st.Trial.Set), err)
	a.notify("%s cannot be used yet: %v", describe(a.st.Trial.Set), err)
	a.undoSettings(a.st.Trial)
	a.st.Trial = nil
	a.save()
}

// cover handles the old copy dying while its replacement is still being checked: visitors are
// then held for a moment instead of being sent to a dead port.
func (a *agent) cover(live bool) (stop func()) {
	if !live {
		return func() {}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	old := a.cur
	go func() {
		defer close(done)
		select {
		case <-old.done:
			a.route(nil)
		case <-quit:
		}
	}()
	return func() { close(quit); <-done }
}

func (a *agent) start(set map[string]Installed, live bool) (*instance, error) {
	inst, err := a.cfg.launchAfter(set, a.out, func() error {
		if live {
			return nil
		}
		if err := a.cfg.syncPlugins(set, a.log.Printf); err != nil {
			return fmt.Errorf("plugins: %w", err)
		}
		return nil
	})
	if err == nil && !live {
		a.console.attach(inst)
	}
	return inst, err
}

func (a *agent) passTrial(inst *instance, live bool) {
	t := a.st.Trial
	watched := &Probation{Since: time.Now()}
	if p := a.st.Probation; p != nil && time.Since(p.Since) < probationTime {
		for _, app := range p.Apps { // still under suspicion if something crashes now
			if _, again := t.Set[app]; !again {
				watched.Apps = append(watched.Apps, app)
			}
		}
	}
	a.st.Probation = watched
	for app, in := range t.Set {
		s := a.st.app(app)
		a.st.Probation.Apps = append(a.st.Probation.Apps, app)
		if s.Active != nil && t.Force {
			s.Bad[s.Active.Version] = "rolled back by hand"
		}
		if s.Previous = s.Active; s.Previous != nil && s.Bad[s.Previous.Version] != "" {
			s.Previous = nil
		}
		s.Active = &in
		delete(s.Chances, in.Version)
	}
	a.cfg.settle(t.Settings)
	a.st.Settings, a.st.Trial = t.Settings, nil
	a.save()
	old := a.cur
	a.cur, a.crashes, a.routed = inst, 0, true
	a.console.attach(inst)
	backends := a.route(inst)
	if live {
		a.drain(old, backends)
	}
	a.log.Printf("now running %s", describe(t.Set))
	a.notify("now running %s", describe(t.Set))
	a.works()
	a.checkNow = true // there may be more, and it also tidies up
}

func (a *agent) failTrial(err error) {
	t := a.st.Trial
	a.undoSettings(t)
	a.st.Trial = nil
	what := describe(t.Set)
	if len(t.Set) > 1 {
		a.st.Solo = map[string]string{}
		for app, in := range t.Set {
			a.st.Solo[app] = in.Version
		}
		a.log.Printf("%s failed together: %v; trying them one at a time", what, err)
	} else {
		for app, in := range t.Set {
			s := a.st.app(app)
			s.Bad[in.Version] = err.Error()
			if s.Previous != nil && s.Previous.Version == in.Version {
				s.Previous = nil // a rollback to it failed, so it is no way back any more
			}
			a.suspect(in)
		}
		a.log.Printf("%s FAILED and is blocked: %v", what, err)
		back := "nothing else to run yet"
		if a.runnable() {
			back = "staying on " + describe(a.active())
		}
		a.notify("%s FAILED (%v); %s", what, err, back)
	}
	a.save()
	a.checkNow = true
}

// resume starts the proven version. Visitors are held until it is ready, however long that
// takes: it worked before, so what is missing is probably something it depends on.
func (a *agent) resume(ctx context.Context) {
	if s := a.st.app(a.serviceName()); a.cfg.Service != nil && !a.cfg.intact(*s.Active) && s.Previous != nil && a.cfg.intact(*s.Previous) {
		// The store could not replace it either. An older working version beats none, and the
		// next check offers the newer one again.
		a.log.Printf("the files of %s are damaged; going back to %s", s.Active.Version, s.Previous.Version)
		a.notify("the files of %s are damaged; going back to %s", s.Active.Version, s.Previous.Version)
		s.Active, s.Previous = s.Previous, nil
		a.settingsFor(a.active())
		a.save()
	}
	set := a.active()
	inst, err := a.start(set, false)
	if err != nil {
		a.log.Printf("cannot start %s: %v", describe(set), err)
		a.fallbackFailed()
		a.crashed()
		return
	}
	a.cur, a.routed = inst, false
	a.overdue = time.Now().Add(inst.run.Ready.Timeout.Or(60 * time.Second))
	go inst.watchReady(ctx)
}

// complained handles a proven version that prints what ready.fail describes. Shortly after an
// update that counts as a crash. Later it is only reported: the program runs, and restarting it
// over and over would make things worse.
func (a *agent) complained(line string) {
	a.fallbackFailed()
	if p := a.st.Probation; p != nil && time.Since(p.Since) < probationTime {
		a.log.Printf("%s said: %s; restarting it", describe(a.cur.set), line)
		a.halt()
		a.crashed()
		return
	}
	a.log.Printf("running %s, although it said: %s", describe(a.cur.set), line)
	a.notify("%s runs, but said: %s", describe(a.cur.set), line)
	a.route(a.cur)
	a.cur.settled.Store(true)
	a.routed = true
	a.works()
}

// late reports a proven version that does not become ready. Shortly after an update the update
// is the likely cause, so it counts as a crash and can lead back to the previous version.
func (a *agent) late() {
	a.overdue = time.Time{}
	a.fallbackFailed()
	if p := a.st.Probation; p != nil && time.Since(p.Since) < probationTime {
		a.log.Printf("%s does not become ready; restarting it", describe(a.cur.set))
		a.halt()
		a.crashed()
		return
	}
	a.log.Printf("%s does not become ready; visitors are held back while slipway keeps checking", describe(a.cur.set))
	a.notify("%s does not become ready; visitors are held back while slipway keeps checking", describe(a.cur.set))
}

// ended handles the app stopping on its own.
func (a *agent) ended() (code int, final bool) {
	code = a.cur.code
	uptime := time.Since(a.cur.started)
	byHand := a.console.stopped(a.cur)
	if !a.routed && !byHand {
		a.fallbackFailed()
	}
	a.route(nil)
	a.console.attach(nil)
	a.cur = nil
	if a.cfg.Restart == "never" || a.cfg.Restart != "always" && (code == 0 || byHand) {
		a.log.Printf("the app stopped with code %d", code)
		return code, true
	}
	if uptime > time.Minute {
		a.crashes = 0
	}
	a.log.Printf("the app stopped with code %d after %s", code, uptime.Round(time.Second))
	a.crashed()
	return 0, false
}

// giveUp goes back to the previous version if a new one keeps crashing soon after it passed.
func (a *agent) giveUp() bool {
	p := a.st.Probation
	if p == nil {
		return false
	}
	if time.Since(p.Since) > probationTime {
		a.st.Probation = nil
		return false
	}
	p.Crashes++
	defer a.save()
	if p.Crashes < probationCrashes {
		return false
	}
	bad := map[string]Installed{}
	for _, app := range p.Apps {
		if s := a.st.app(app); s.Active != nil && s.Previous != nil && s.Bad[s.Previous.Version] == "" {
			bad[app] = *s.Active
		}
	}
	a.st.Probation = nil
	if len(bad) == 0 {
		return false // nothing to go back to
	}
	for app, in := range bad {
		s := a.st.app(app)
		s.Bad[in.Version] = fmt.Sprintf("crashed %d times within %s of the update", probationCrashes, probationTime)
		if len(bad) > 1 {
			s.Bad[in.Version] += "; updated together: " + describe(bad)
		}
		s.Active, s.Previous = s.Previous, nil
	}
	a.wentBack(bad)
	a.settingsFor(a.active())
	a.crashes, a.retryAt = 0, time.Time{}
	a.log.Printf("%s keeps crashing and is blocked; going back to %s", describe(bad), describe(a.active()))
	a.notify("%s keeps crashing and is blocked; going back to %s", describe(bad), describe(a.active()))
	return true
}

func (a *agent) crashed() {
	if a.giveUp() {
		return
	}
	a.crashes++
	wait := min(time.Second<<min(a.crashes-1, 6), time.Minute)
	a.retryAt = time.Now().Add(wait)
	a.log.Printf("restarting in %s", wait)
	if a.crashes == 3 {
		a.notify("%s keeps crashing", describe(a.active()))
	}
}

func (a *agent) halt() {
	if a.cur != nil {
		a.route(nil)
		a.cur.stop()
		a.console.attach(nil)
		a.cur = nil
	}
}

// route points every public address at inst and returns the backends it replaced.
func (a *agent) route(inst *instance) (old []*backend) {
	for name, p := range a.proxies {
		addr := ""
		if inst != nil {
			addr = inst.ports[name]
		}
		var gone <-chan struct{}
		if inst != nil {
			gone = inst.done
		}
		old = append(old, p.swap(addr, gone))
	}
	return old
}

// drain lets the old copy finish its open connections, then stops it.
func (a *agent) drain(old *instance, backends []*backend) {
	done := make(chan struct{})
	a.draining = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(a.quit, a.cfg.Drain.Or(30*time.Second))
		defer cancel()
		for _, b := range backends {
			b.drain(ctx)
		}
		old.stop()
	}()
}

func (a *agent) waitDrain() {
	if a.draining != nil {
		<-a.draining
		a.draining = nil
	}
}

func (a *agent) drained() bool {
	if a.draining != nil {
		select {
		case <-a.draining:
			a.draining = nil
		default:
			return false
		}
	}
	return true
}

func (a *agent) tidy() {
	if a.drained() && a.cur != nil {
		a.cfg.prune(a.st, a.cur.set)
	}
}

func (a *agent) save() bool {
	if err := a.st.save(a.cfg.Dir); err != nil {
		a.log.Printf("cannot save state: %v", err)
		return false
	}
	return true
}

func describe(set map[string]Installed) string {
	if len(set) == 0 {
		return "the app"
	}
	var out []string
	for _, in := range set {
		out = append(out, in.App+" "+in.Version)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// notify posts to a Discord or Slack style webhook without ever holding up the app.
func (a *agent) notify(format string, args ...any) {
	if a.cfg.hook == "" {
		return
	}
	host, _ := os.Hostname()
	msg := "[" + host + "] " + fmt.Sprintf(format, args...)
	body, _ := json.Marshal(map[string]any{"content": msg, "text": msg, "allowed_mentions": map[string]any{"parse": []string{}}})
	go func() {
		c := &http.Client{Timeout: 10 * time.Second}
		resp, err := c.Post(a.cfg.hook, "application/json", bytes.NewReader(body))
		if err != nil {
			a.log.Print("webhook could not be reached") // the error would contain the secret URL
			return
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			a.log.Printf("webhook answered HTTP %d", resp.StatusCode)
		}
	}()
}

// Fetch verifies and unpacks the current versions into to without running anything. It is for
// image builds and init containers, where the platform does the restarting.
func Fetch(ctx context.Context, cfg *Config, to string) (map[string]release.Manifest, error) {
	if old, err := os.ReadDir(to); err == nil && len(old) > 0 {
		// Mixing two versions would leave files behind that the new one no longer has.
		return nil, fmt.Errorf("%s is not empty; fetch into a new folder and swap them", to)
	}
	res := cfg.stage(ctx, &State{Apps: map[string]*AppState{}}, false)
	out := map[string]release.Manifest{}
	for _, f := range cfg.follows() {
		if err := res.errs[f.App]; err != nil {
			return nil, fmt.Errorf("%s: %w", f.App, err)
		}
		in := res.want[f.App]
		m, err := cfg.manifest(in)
		if err != nil {
			return nil, err
		}
		dest := to
		if cfg.Service != f {
			dest = to + "/" + f.To
		}
		if err := os.CopyFS(dest, os.DirFS(cfg.files(in))); err != nil {
			return nil, err
		}
		out[f.App] = m
	}
	return out, nil
}
