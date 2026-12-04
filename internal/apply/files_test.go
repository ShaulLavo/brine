package apply

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

type fileCall struct {
	op      string
	intent  string
	effects int
	digests []string
}

// fileStore records each call and forwards it to a real store in a private
// home, so tests can check the bytes a unit would mount.
type fileStore struct {
	r     *rig
	store appfiles.Store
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

func (s *fileStore) Publish(ctx context.Context, app string, files []policy.File) error {
	if app != "hello" {
		panic("published files for another app")
	}
	s.calls = append(s.calls, fileCall{"publish", s.r.intent, len(s.r.effects), digests(files)})
	if s.fail {
		return errors.New("store unavailable")
	}
	return s.store.Publish(ctx, app, files)
}
func (s *fileStore) Prune(ctx context.Context, app string, keep []string) error {
	if app != "hello" {
		panic("pruned another app")
	}
	s.calls = append(s.calls, fileCall{"prune", s.r.intent, len(s.r.effects), slices.Sorted(slices.Values(keep))})
	return s.store.Prune(ctx, app, keep)
}

func (s *fileStore) ops() []string {
	out := []string{}
	for _, c := range s.calls {
		out = append(out, c.op+"@"+c.intent)
	}
	return out
}

// requireStored checks that f's store entry holds exactly f's bytes, sealed.
func (s *fileStore) requireStored(t *testing.T, f policy.File) {
	t.Helper()
	entries, err := s.store.Inspect(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(f.SHA256, "sha256:")
	got, err := os.ReadFile(filepath.Join(s.store.Home, appfiles.Directory, "hello", name)) // #nosec G304 -- Test-owned temporary store.
	if err != nil || string(got) != string(f.Content) {
		t.Fatalf("stored %q, want %q: %v", got, f.Content, err)
	}
	if !slices.Contains(entries, appfiles.Entry{Name: name, Digest: f.SHA256, Sealed: true}) {
		t.Fatalf("entry not sealed: %+v", entries)
	}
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
	store := &fileStore{r: r, store: appfiles.Store{Home: t.TempDir()}}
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
	if r.state != Succeeded || !reflect.DeepEqual(store.ops(), []string{"publish@stage_unit", "publish@start_unit", "prune@commit"}) {
		t.Fatalf("state %s calls %+v", r.state, store.calls)
	}
	publish, prune := store.calls[0], store.calls[2]
	if r.effects[publish.effects-1] != "ensure_secrets" || !reflect.DeepEqual(publish.digests, []string{next.SHA256}) {
		t.Fatalf("publish %+v effects %v", publish, r.effects)
	}
	want := slices.Sorted(slices.Values([]string{old.SHA256, next.SHA256}))
	if publish.effects >= prune.effects || !reflect.DeepEqual(prune.digests, want) {
		t.Fatalf("prune %+v, want keep %v", prune, want)
	}
	store.requireStored(t, next)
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

// A failed candidate restarts the previous unit; its bind source must hold the
// previous release's bytes even when the store lost them.
func TestAutomaticRollbackRepublishesPreviousFiles(t *testing.T) {
	old := deliveredFile(`{"v":1}`)
	next := deliveredFile(`{"v":2}`)
	r, store := fileRig(t, []policy.File{old}, []policy.File{next})
	r.failStep = "check_direct"
	failure(t, r.run(), RolledBack, "check_direct")
	if got := store.ops(); !reflect.DeepEqual(got, []string{"publish@stage_unit", "publish@start_unit", "publish@rollback_start"}) {
		t.Fatalf("calls %v", got)
	}
	if last := store.calls[2]; !reflect.DeepEqual(last.digests, []string{old.SHA256}) {
		t.Fatalf("rollback published %v", last.digests)
	}
	store.requireStored(t, old)
}

// brine rollback deploys a retained release's stored desired input. Its bytes
// come from that input even after commit pruned the entry.
func TestRollbackDeployRestoresPrunedFiles(t *testing.T) {
	historical := deliveredFile(`{"v":1}`)
	current := deliveredFile(`{"v":2}`)
	r, store := fileRig(t, []policy.File{current}, []policy.File{historical})
	if err := store.store.Publish(t.Context(), "hello", []policy.File{historical, current}); err != nil {
		t.Fatal(err)
	}
	if err := store.store.Prune(t.Context(), "hello", []string{current.SHA256}); err != nil {
		t.Fatal(err)
	}
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	store.requireStored(t, historical)
	store.requireStored(t, current)
}

// Forward recovery skips a completed stage_unit. The resumed start republishes,
// so a bind source lost in the crash is restored before the unit starts.
func TestResumedStartRepublishesFiles(t *testing.T) {
	next := deliveredFile(`{"v":2}`)
	r := newRig(t, false)
	r.desired.Files = []policy.File{next}
	r.facts.Input.Desired = r.desired
	var err error
	if r.plan, err = plan.Build(r.facts.Input); err != nil || r.plan.Kind != plan.Create {
		t.Fatalf("plan %v %v", r.plan.Conflicts, err)
	}
	store := &fileStore{r: r, store: appfiles.Store{Home: t.TempDir()}}
	r.executor.Files = store
	r.executor.Facts = FactsFunc(func(context.Context) (Facts, error) { return r.facts, nil })
	r.intent = "quiesce_old"
	r.state = Quiescing
	events := recoveryEvents("preflight", "pull_image", "verify_image", "ensure_secrets", "stage_unit", "quiesce_old")
	assessment, err := r.executor.InspectRecovery(context.Background(), Operation{ID: "operation-1", PlanID: r.plan.Hash, State: Quiescing}, r.plan, r.desired, events)
	if err != nil || assessment.Action != ResumeForward {
		t.Fatalf("action %s error %v", assessment.Action, err)
	}
	if err := r.executor.Recover(context.Background(), assessment); err != nil {
		t.Fatal(err)
	}
	if r.state != Succeeded || !reflect.DeepEqual(store.ops(), []string{"publish@start_unit", "prune@commit"}) {
		t.Fatalf("state %s calls %v", r.state, store.ops())
	}
	store.requireStored(t, next)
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
			r.active = action != plan.StartApp
			if err := r.executor.Run(context.Background(), "operation-1", r.plan, r.desired); err != nil {
				t.Fatal(err)
			}
			if r.state != Succeeded || !reflect.DeepEqual(store.ops(), []string{"publish@start_unit"}) || !reflect.DeepEqual(store.calls[0].digests, []string{committed.SHA256}) {
				t.Fatalf("state %s calls %+v", r.state, store.calls)
			}
			store.requireStored(t, committed)
		})
	}
}
