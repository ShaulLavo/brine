package apply

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/systemd"
)

type fileCall struct {
	op      string
	intent  string
	effects int
	digests []string
}

type fileStore struct {
	r     *rig
	calls []fileCall
	fail  bool
}

func digests(files []policy.File) []string {
	out := []string{}
	for _, f := range files {
		out = append(out, f.SHA256)
	}
	return out
}

func (s *fileStore) Publish(_ context.Context, app string, files []policy.File) error {
	if app != "hello" {
		panic("published files for another app")
	}
	s.calls = append(s.calls, fileCall{"publish", s.r.intent, len(s.r.effects), digests(files)})
	if s.fail {
		return errors.New("store unavailable")
	}
	return nil
}
func (s *fileStore) Prune(_ context.Context, app string, keep []string) error {
	if app != "hello" {
		panic("pruned another app")
	}
	s.calls = append(s.calls, fileCall{"prune", s.r.intent, len(s.r.effects), slices.Sorted(slices.Values(keep))})
	return nil
}

func deliveredFile(content string) policy.File {
	return policy.File{Path: "/etc/app.json", SHA256: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))), Content: []byte(content)}
}

// fileRig rebuilds the update rig with files on the committed and the new release.
func fileRig(t *testing.T, old, next []policy.File) (*rig, *fileStore) {
	t.Helper()
	r := newRig(t, true)
	state := r.facts.Input.State
	state.Releases = slices.Clone(state.Releases)
	oldDesired := r.oldDesired
	oldDesired.Files = old
	state.Releases[0].Desired = oldDesired
	oldPlan, err := plan.Build(plan.Input{Desired: oldDesired, Snapshot: r.facts.Input.Snapshot, Image: r.facts.Input.Image, State: state})
	if err != nil || oldPlan.Kind == plan.Conflict {
		t.Fatalf("old plan %v %v", oldPlan.Conflicts, err)
	}
	r.oldDesired, r.oldPlan, r.release.PlanID = oldDesired, oldPlan, oldPlan.Hash
	desired := r.desired
	desired.Files = next
	r.facts.Input = plan.Input{Desired: desired, Snapshot: r.facts.Input.Snapshot, Image: r.facts.Input.Image, State: state}
	r.plan, err = plan.Build(r.facts.Input)
	if err != nil || r.plan.Kind == plan.Conflict {
		t.Fatalf("plan %v %v", r.plan.Conflicts, err)
	}
	r.desired = desired
	store := &fileStore{r: r}
	r.executor.Files = store
	return r, store
}

func TestDeployPublishesFilesBeforeStagingAndPrunesAfterCommit(t *testing.T) {
	old := deliveredFile(`{"v":1}`)
	next := deliveredFile(`{"v":2}`)
	r, store := fileRig(t, []policy.File{old}, []policy.File{next})
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	if r.state != Succeeded || len(store.calls) != 2 {
		t.Fatalf("state %s calls %+v", r.state, store.calls)
	}
	publish, prune := store.calls[0], store.calls[1]
	if publish.op != "publish" || publish.intent != "stage_unit" || r.effects[publish.effects-1] != "ensure_secrets" || !reflect.DeepEqual(publish.digests, []string{next.SHA256}) {
		t.Fatalf("publish %+v effects %v", publish, r.effects)
	}
	want := slices.Sorted(slices.Values([]string{old.SHA256, next.SHA256}))
	if prune.op != "prune" || prune.intent != "commit" || publish.effects >= prune.effects || !reflect.DeepEqual(prune.digests, want) {
		t.Fatalf("prune %+v, want keep %v", prune, want)
	}
}

func TestDeployWithoutStoreRefusesFilesBeforeInstall(t *testing.T) {
	r, store := fileRig(t, nil, []policy.File{deliveredFile("{}")})
	store.fail = true
	failure(t, r.run(), Failed, "stage_unit")
	if slices.Contains(r.effects, "stage_unit") || slices.Contains(r.effects, "install_unit") {
		t.Fatalf("staged a unit without its files: %v", r.effects)
	}
	r, _ = fileRig(t, nil, []policy.File{deliveredFile("{}")})
	r.executor.Files = nil
	failure(t, r.run(), Failed, "stage_unit")
}

func TestLifecycleStartRepublishesCommittedFiles(t *testing.T) {
	committed := deliveredFile("{}")
	for _, action := range []plan.ChangeKind{plan.StartApp, plan.RestartApp} {
		t.Run(string(action), func(t *testing.T) {
			r, store := fileRig(t, []policy.File{committed}, []policy.File{committed})
			r.desired = r.oldDesired
			r.facts.Input.Desired = r.oldDesired
			p, err := plan.BuildLifecycle(r.facts.Input, action)
			if err != nil || p.Kind == plan.Conflict {
				t.Fatal(p, err)
			}
			r.plan = p
			r.executor.Systemd.(*systemd.Fake).JobPendingFunc = func(context.Context, systemd.Unit) (bool, error) { return false, nil }
			r.executor.Systemd.(*systemd.Fake).ShowFunc = func(context.Context, systemd.Unit) (systemd.Properties, error) {
				if r.active {
					return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
				}
				return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
			}
			r.executor.Podman.(*podman.Fake).ContainerStateFunc = func(context.Context, podman.Name) (podman.ContainerState, error) {
				return podman.ContainerState{Running: r.active, Status: map[bool]string{true: "running", false: "exited"}[r.active]}, nil
			}
			if action == plan.StartApp {
				r.active = false
			}
			if err := r.executor.Run(context.Background(), "operation-1", r.plan, r.desired); err != nil {
				t.Fatal(err)
			}
			if r.state != Succeeded || len(store.calls) != 1 || store.calls[0].op != "publish" || store.calls[0].intent != "start_unit" || !reflect.DeepEqual(store.calls[0].digests, []string{committed.SHA256}) {
				t.Fatalf("state %s calls %+v", r.state, store.calls)
			}
		})
	}
}
