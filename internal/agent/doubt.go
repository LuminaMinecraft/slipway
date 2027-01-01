package agent

import "slices"

// Doubt is open from the moment a release is blocked until the version before it has shown whose
// fault that was. If that one does not start either, the cause is something both need: a mistake
// in the settings, a database that is down, a full disk.
type Doubt struct {
	Blocked []Installed `json:"blocked"`
	// Undo lists versions that were in use until they kept crashing. If going back did not help,
	// they are used again.
	Undo     []Installed `json:"undo,omitempty"`
	Failures int         `json:"failures,omitempty"` // starts of the version before that failed
}

// maxChances is how often a blocked version is tried again because the one before failed too.
// A release that leaves damage behind, so that nothing starts after it, must not go on forever.
const maxChances = 2

// suspect opens a doubt about versions that were just blocked. It only makes sense if the next
// thing to start is the version before them.
func (a *agent) suspect(blocked ...Installed) {
	if a.cur != nil || !a.runnable() {
		return
	}
	if a.st.Doubt == nil {
		a.st.Doubt = &Doubt{}
	}
	a.st.Doubt.Blocked = append(a.st.Doubt.Blocked, blocked...)
}

// wentBack opens a doubt about versions that were in use and have just been replaced by the ones
// before them. What failed so far says nothing about those, so counting starts again.
func (a *agent) wentBack(from map[string]Installed) {
	for _, in := range from {
		a.suspect(in)
	}
	if d := a.st.Doubt; d != nil {
		d.Failures = 0
		for app, in := range from {
			d.Undo = slices.DeleteFunc(d.Undo, func(old Installed) bool { return old.App == app })
			d.Undo = append(d.Undo, in)
		}
	}
}

// fallbackFailed is told when a proven version ends, or gives up waiting, before it was ready.
func (a *agent) fallbackFailed() {
	d := a.st.Doubt
	if d == nil {
		return
	}
	if d.Failures++; d.Failures == 1 {
		const text = "%s does not start either, so the update may not be to blame; look for a problem on this server, such as a mistake in the settings"
		a.log.Printf(text, describe(a.active()))
		a.notify(text, describe(a.active()))
	}
	if d.Failures >= probationCrashes && len(d.Undo) > 0 {
		for _, in := range d.Undo {
			s := a.st.app(in.App)
			delete(s.Bad, in.Version)
			s.Previous, s.Active = s.Active, &in
		}
		d.Undo, a.st.Probation = nil, nil
		a.log.Printf("going back did not help; using %s again", describe(a.active()))
	}
	a.save()
}

// works is told when a version is ready, which settles the doubt: what is wrong with the blocked
// versions is their own, or it has been fixed meanwhile.
func (a *agent) works() {
	d := a.st.Doubt
	if d == nil {
		return
	}
	a.st.Doubt = nil
	for _, in := range d.Blocked {
		s := a.st.app(in.App)
		if d.Failures == 0 || s.Bad[in.Version] == "" || s.Chances[in.Version] >= maxChances {
			continue
		}
		s.Chances[in.Version]++
		delete(s.Bad, in.Version)
		a.log.Printf("%s %s gets another chance, because the version before it did not start either", in.App, in.Version)
		a.checkNow = true
	}
	a.save()
}

// excusable reports whether a blocked version is going to get another chance.
func (s *State) excusable(app, version string) bool {
	if s.Doubt == nil || s.Doubt.Failures == 0 || s.app(app).Chances[version] >= maxChances {
		return false
	}
	for _, in := range s.Doubt.Blocked {
		if in.App == app && in.Version == version {
			return true
		}
	}
	return false
}
