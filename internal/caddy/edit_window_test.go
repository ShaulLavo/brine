package caddy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The moments at which an operator can save a file while an operation runs.
const (
	afterAdapt   = "after the last validation"
	afterSwitch  = "after the switch"
	duringReload = "during the reload"
)

// editRig has gen-1 with hello and gen-2 with hello and other, both published
// from one main config. Every operation reads main as it is on disk.
type editRig struct {
	m             *Manager
	root          string
	main          []byte
	v             *fakeValidator
	r             *fakeReloader
	first, second State
}

func newEditRig(t *testing.T) *editRig {
	t.Helper()
	m, root, main, before, v, r := setup(t)
	rig := &editRig{m: m, root: root, main: main, v: v, r: r}
	first, err := m.Apply(t.Context(), rig.config, before, Put(fixtureSite(t)))
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Apply(t.Context(), rig.config, first.Next, Put(otherSite(t)))
	if err != nil {
		t.Fatal(err)
	}
	rig.first, rig.second = first.Next, second.Next
	return rig
}

func (r *editRig) config(context.Context) ([]byte, error) { return r.main, nil }

// edit changes the main config or one managed file.
func (r *editRig) edit(t *testing.T, file string) {
	t.Helper()
	if file == "main" {
		r.main = editMain(t, r.main, "respond ok", "respond later")
		return
	}
	if err := os.WriteFile(filepath.Join(r.root, file), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
}

// editWindow describes one operation that switches or reloads.
type editWindow struct {
	name string
	// prepare brings the rig to the state right before the operation.
	prepare func(*testing.T, *editRig)
	run     func(*testing.T, *editRig) error
	// checks and reloads count until the ones that belong to the final switch.
	checks, reloads int
	from, to        string
	switched        string
	files           []string
	// undone operations point current back when nothing was reloaded.
	undone bool
	// A withdrawal is complete once Caddy reloaded.
	withdraws bool
}

// refused describes the state after an edit at moment.
func (w editWindow) refused(moment string) (current string, usable bool) {
	if w.name == "failed reload" {
		return w.to, false
	}
	if moment == afterAdapt || moment == afterSwitch && w.undone {
		return w.from, true
	}
	return w.to, false
}

func editWindows() []editWindow {
	restore := func(t *testing.T, r *editRig) error {
		return r.m.Restore(t.Context(), r.config, r.second, r.first)
	}
	publish := func(t *testing.T, r *editRig) error {
		_, err := r.m.Apply(t.Context(), r.config, r.second, Put(otherSite(t)))
		return err
	}
	withdraw := func(t *testing.T, r *editRig) error {
		_, err := r.m.Apply(t.Context(), r.config, r.second, Remove("other"))
		return err
	}
	return []editWindow{
		{name: "publish", run: publish, checks: 1, reloads: 1, from: "gen-2", to: "gen-3", switched: "current-synced", files: []string{"main", "gen-2/other.caddy", "gen-3/hello.caddy"}, undone: true},
		{name: "withdraw", run: withdraw, checks: 1, reloads: 1, from: "gen-2", to: "gen-3", switched: "current-synced", files: []string{"main", "gen-2/other.caddy", "gen-3/hello.caddy"}, undone: true, withdraws: true},
		{name: "failed reload", prepare: func(_ *testing.T, r *editRig) {
			r.r.errors = []error{nil, nil, errors.New("reload refused")}
		}, run: publish, checks: 2, reloads: 2, from: "gen-3", to: "gen-2", switched: "rollback-current-synced", files: []string{"main", "gen-2/other.caddy", "gen-3/hello.caddy"}},
		{name: "restore", run: restore, checks: 1, reloads: 1, from: "gen-2", to: "gen-1", switched: "restore-current-synced", files: []string{"main", "gen-1/hello.caddy", "gen-2/other.caddy"}},
		{name: "restore again", prepare: func(t *testing.T, r *editRig) {
			if err := restore(t, r); err != nil {
				t.Fatal(err)
			}
		}, run: restore, checks: 1, reloads: 1, from: "gen-1", to: "gen-1", files: []string{"main", "gen-1/hello.caddy", "gen-2/other.caddy"}},
		{name: "settle withdrawal", prepare: func(t *testing.T, r *editRig) {
			if err := withdraw(t, r); err != nil {
				t.Fatal(err)
			}
		}, run: func(t *testing.T, r *editRig) error {
			disk, err := r.m.Observe()
			if err != nil {
				return err
			}
			return r.m.SettleWithdrawal(t.Context(), r.config, r.second, disk, "other")
		}, checks: 1, reloads: 1, from: "gen-3", to: "gen-3", files: []string{"main", "gen-3/hello.caddy"}, withdraws: true},
	}
}

// hook runs edit at the moment and reports how many reloads must have run then.
func (w editWindow) hook(r *editRig, moment string, edit func()) int {
	checks, reloads := r.v.adaptCalls+w.checks, r.r.calls+w.reloads
	switch moment {
	case afterAdapt:
		r.v.afterAdapt = func() {
			if r.v.adaptCalls == checks {
				edit()
			}
		}
	case afterSwitch:
		r.m.checkpoint = func(step string) error {
			if step == w.switched {
				edit()
			}
			return nil
		}
	case duringReload:
		r.r.observe = func() {
			if r.r.calls == reloads {
				edit()
			}
		}
		return reloads
	}
	return reloads - 1
}

func TestEditsAroundAReloadAreRefusedOrReported(t *testing.T) {
	for _, w := range editWindows() {
		for _, moment := range []string{afterAdapt, afterSwitch, duringReload} {
			if moment == afterSwitch && w.switched == "" {
				continue
			}
			for _, file := range w.files {
				t.Run(w.name+"/"+moment+"/"+file, func(t *testing.T) {
					t.Parallel()
					r := newEditRig(t)
					if w.prepare != nil {
						w.prepare(t, r)
					}
					edited := false
					reloads := w.hook(r, moment, func() { edited = true; r.edit(t, file) })
					err := w.run(t, r)
					want, usable := w.refused(moment)
					if w.withdraws && moment == duringReload {
						want, usable = w.to, true
					}
					if !edited || (err == nil) != (w.withdraws && moment == duringReload) || r.r.calls != reloads {
						t.Fatalf("edited %v, error %v, reloads %d after %d", edited, err, r.r.calls, reloads)
					}
					requireCurrent(t, r.root, want)
					// A result that may be served needs reconciliation.
					if _, err := r.m.selected(); err != nil || r.m.stopped == usable {
						t.Fatal("manager state after the edit", r.m.stopped, err)
					}
				})
			}
		}
	}
}

func TestUneditedOperationsReloadOnce(t *testing.T) {
	for _, w := range editWindows() {
		t.Run(w.name, func(t *testing.T) {
			r := newEditRig(t)
			if w.prepare != nil {
				w.prepare(t, r)
			}
			reloads := r.r.calls + w.reloads
			if err := w.run(t, r); (err != nil) != (w.name == "failed reload") || r.r.calls != reloads {
				t.Fatal(err, r.r.calls)
			}
			requireCurrent(t, r.root, w.to)
			if _, err := r.m.Observe(); err != nil {
				t.Fatal("manager stopped after a clean result", err)
			}
		})
	}
}

// Both generations count even when current already selects the restored one.
func TestRepeatedRestoreRefusesEarlierEdits(t *testing.T) {
	for _, file := range []string{"main", "gen-1/hello.caddy", "gen-2/other.caddy"} {
		t.Run(file, func(t *testing.T) {
			r := newEditRig(t)
			if err := r.m.Restore(t.Context(), r.config, r.second, r.first); err != nil {
				t.Fatal(err)
			}
			reloads := r.r.calls
			r.edit(t, file)
			if err := r.m.Restore(t.Context(), r.config, r.second, r.first); err == nil || r.r.calls != reloads {
				t.Fatalf("edited %s: error %v, reloads %d, want a refusal after %d", file, err, r.r.calls, reloads)
			}
			requireCurrent(t, r.root, "gen-1")
		})
	}
}

// The failed reload may be the edit's fault, so the fallback validates the
// previous generation too.
func TestFailedReloadValidatesThePreviousGeneration(t *testing.T) {
	r := newEditRig(t)
	r.r.errors = []error{nil, nil, errors.New("reload refused")}
	r.r.observe = func() { r.v.err = errors.New("invalid candidate") }
	result, err := r.m.Apply(t.Context(), r.config, r.second, Remove("other"))
	if err == nil || result.Outcome != RecoveryRequired || r.r.calls != 3 {
		t.Fatalf("outcome %s after %d reloads: %v", result.Outcome, r.r.calls, err)
	}
	requireCurrent(t, r.root, "gen-2")
}
