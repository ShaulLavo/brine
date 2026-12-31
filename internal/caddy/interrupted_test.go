package caddy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// reopen returns a manager as the next process opens it.
func (r *editRig) reopen(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(r.root, r.v, r.r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestInterruptedRestoreCanBeRepeated(t *testing.T) {
	for _, step := range []string{"", "restore-link-created", "restore-current-renamed", "restore-current-synced"} {
		t.Run("stopped at "+step, func(t *testing.T) {
			r := newEditRig(t)
			r.m.checkpoint = func(got string) error {
				if got == step {
					return errors.New("crash")
				}
				return nil
			}
			if err := r.m.Restore(t.Context(), r.config, r.second, r.first); (err == nil) != (step == "") {
				t.Fatal(err)
			}
			reopened := r.reopen(t)
			installed, previous, err := reopened.Interrupted(t.Context(), r.config, State{Files: r.first.Files, Sites: r.first.Sites}, otherSite(t))
			if err != nil || installed.Generation != 2 || previous.Generation != 1 {
				t.Fatal(installed.Generation, previous.Generation, err)
			}
			reloads := r.r.calls
			if err = reopened.Restore(t.Context(), r.config, installed, previous); err != nil || r.r.calls != reloads+1 {
				t.Fatal(err, r.r.calls-reloads)
			}
			requireCurrent(t, r.root, "gen-1")
		})
	}
}

func TestInterruptedRefusesChangedEvidence(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *editRig) error{
		"main config":          func(t *testing.T, r *editRig) error { r.edit(t, "main"); return nil },
		"published generation": func(t *testing.T, r *editRig) error { r.edit(t, "gen-2/other.caddy"); return nil },
		"previous generation":  func(t *testing.T, r *editRig) error { r.edit(t, "gen-1/hello.caddy"); return nil },
		"published copy":       func(_ *testing.T, r *editRig) error { return os.Remove(filepath.Join(r.root, "candidate-gen-2.caddy")) },
		"current": func(_ *testing.T, r *editRig) error {
			if err := os.Remove(filepath.Join(r.root, "current")); err != nil {
				return err
			}
			return errors.Join(os.Mkdir(filepath.Join(r.root, "gen-0"), 0700), os.Symlink("gen-0", filepath.Join(r.root, "current")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEditRig(t)
			if err := change(t, r); err != nil {
				t.Fatal(err)
			}
			if installed, previous, err := r.reopen(t).Interrupted(t.Context(), r.config, State{Files: r.first.Files, Sites: r.first.Sites}, otherSite(t)); err == nil {
				t.Fatal("accepted", installed.Generation, previous.Generation)
			}
		})
	}
}

// The copy of the published config proves the first comparison only.
func TestRestoreNeedsThePublishedCopyOnce(t *testing.T) {
	for _, moment := range []string{afterAdapt, afterSwitch, duringReload} {
		t.Run(moment, func(t *testing.T) {
			r := newEditRig(t)
			w := editWindow{checks: 1, reloads: 1, switched: "restore-current-synced"}
			w.hook(r, moment, func() {
				if err := os.Remove(filepath.Join(r.root, "candidate-gen-2.caddy")); err != nil {
					t.Error(err)
				}
			})
			if err := r.m.Restore(t.Context(), r.config, r.second, r.first); err != nil {
				t.Fatal(err)
			}
			requireCurrent(t, r.root, "gen-1")
			if err := r.m.Restore(t.Context(), r.config, r.second, r.first); err == nil {
				t.Fatal("a new restore accepted a missing copy")
			}
		})
	}
}
