package host

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	checkpointPlan     = "retained-plan"
	checkpointDatabase = "main"
)

// checkpointFixture holds one retained review of every step kind, all recorded
// under the policy it was built with.
type checkpointFixture struct {
	app    spec.App
	input  plan.Input
	review store.DeploymentCheckpointReview
}

func checkpointDesired(t *testing.T, app spec.App, edited bool) policy.Desired {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	if edited {
		raw = bytes.Replace(raw, []byte("memory_mb = 512"), []byte("memory_mb = 256"), 1)
	}
	pol, err := policy.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture declares no database, which Normalize requires for artifacts.
	app.SchemaArtifacts = nil
	desired, err := policy.Normalize(app, pol)
	if err != nil {
		t.Fatal(err)
	}
	return desired
}

func newCheckpointFixture(t *testing.T, requester string, lifecycle plan.ChangeKind) checkpointFixture {
	t.Helper()
	raw, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	app, err := spec.Parse(bytes.ReplaceAll(raw, []byte("example/hello"), []byte("team/hello")))
	if err != nil {
		t.Fatal(err)
	}
	definition := data.SQLiteSchemaDefinition{Database: checkpointDatabase, Marker: "v1", CatalogSHA256: data.EmptyCatalogSHA256}
	app.SchemaArtifacts = []data.SchemaArtifact{{Definition: definition, Digest: "sha256:" + strings.Repeat("a", 64)}}
	desired := checkpointDesired(t, app, false)
	identity := target.Identity{ID: "fixture-host"}
	encoded, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(encoded)
	targetHash := "sha256:" + hex.EncodeToString(sum[:])
	init := datainit.Plan{
		Request:    datainit.Request{App: string(app.Name), FirstReleasePlan: checkpointPlan, Artifact: app.SchemaArtifacts[0].Digest},
		PolicyHash: desired.PolicyHash, TargetHash: targetHash, Definition: definition,
		Database: data.SQLiteDatabaseBinding{Name: checkpointDatabase},
	}
	init.Requester, err = datainit.ParseRequester(requester)
	if err != nil {
		t.Fatal(err)
	}
	scope := store.CredentialScope{Database: data.SQLiteDatabaseBinding{Name: checkpointDatabase, ReplicaBindingID: "binding"}, Replica: data.ReplicaBinding{EpochID: "epoch", Destination: data.Destination{Reference: "primary", CredentialRef: "primary"}}}
	return checkpointFixture{
		app:   app,
		input: plan.Input{Desired: desired, Snapshot: target.Snapshot{Identity: identity}},
		review: store.DeploymentCheckpointReview{
			Plan: &plan.Plan{App: string(app.Name), Target: identity, Lifecycle: lifecycle}, Desired: &desired, InitPlan: &init,
			CredentialRecord: &store.CredentialRecord{Kind: "plan", App: string(app.Name), Requester: requester, PlanID: checkpointPlan, TargetHash: targetHash, PolicyHash: desired.PolicyHash, BindingID: "binding", EpochID: "epoch", Destination: "primary", CredentialRef: "primary"},
			CredentialScopes: []store.CredentialScope{scope},
		},
	}
}

func TestCheckpointAcrossAPolicyChangeStillBindsTheStep(t *testing.T) {
	requester := "deploy:" + strings.Repeat("a", 64)
	service := Service{Requester: requester}
	foreignTarget := func(f *checkpointFixture) { f.input.Snapshot.Identity.ID = "another-host" }
	foreignApp := func(f *checkpointFixture) { f.app.Name = "another" }
	changedSpec := func(f *checkpointFixture) {
		f.app.ContainerPort++
		f.input.Desired.ContainerPort++
	}
	steps := []struct {
		step, database string
		lifecycle      plan.ChangeKind
		refusals       map[string]func(*checkpointFixture)
	}{
		{"preparation", "", plan.PrepareData, map[string]func(*checkpointFixture){
			"target": foreignTarget, "app": foreignApp, "spec": changedSpec,
			"step": func(f *checkpointFixture) { f.review.Plan.Lifecycle = "" },
		}},
		{"release", "", "", map[string]func(*checkpointFixture){
			"target": foreignTarget, "app": foreignApp, "spec": changedSpec,
			"step": func(f *checkpointFixture) { f.review.Plan.Lifecycle = plan.PrepareData },
		}},
		{"initialization", checkpointDatabase, plan.PrepareData, map[string]func(*checkpointFixture){
			"target": foreignTarget, "app": foreignApp, "spec": changedSpec,
			"database": func(f *checkpointFixture) { f.review.InitPlan.Database.Name = "another" },
		}},
		{"credentials", checkpointDatabase, plan.PrepareData, map[string]func(*checkpointFixture){
			"target": foreignTarget, "app": foreignApp,
			"requester": func(f *checkpointFixture) { f.review.CredentialRecord.Requester = "another" },
			"plan":      func(f *checkpointFixture) { f.review.CredentialRecord.PlanID = "another" },
			"database":  func(f *checkpointFixture) { f.review.CredentialScopes[0].Database.Name = "another" },
		}},
	}
	for _, c := range steps {
		t.Run(c.step, func(t *testing.T) {
			check := func(edit func(*checkpointFixture)) (dispatch.DeploymentCheckpoint, error) {
				f := newCheckpointFixture(t, requester, c.lifecycle)
				edit(&f)
				q := dispatch.DeploymentCheckpointArgs{PlanID: checkpointPlan, Step: c.step, Database: c.database}
				return service.validateCheckpointReview(f.app, q, f.input, f.review, dispatch.DeploymentCheckpoint{PlanID: q.PlanID})
			}
			editPolicy := func(f *checkpointFixture) { f.input.Desired = checkpointDesired(t, f.app, true) }

			current, err := check(func(*checkpointFixture) {})
			if err != nil || current.PolicyChanged {
				t.Fatalf("unchanged policy = %+v, %v", current, err)
			}
			changed, err := check(editPolicy)
			if err != nil || !changed.PolicyChanged {
				t.Fatalf("edited policy = %+v, %v", changed, err)
			}
			for name, substitute := range c.refusals {
				_, err := check(func(f *checkpointFixture) {
					editPolicy(f)
					substitute(f)
				})
				if !result.HasCode(err, result.Conflict) {
					t.Errorf("substituted %s = %v, want %s", name, err, result.Conflict)
				}
			}
		})
	}
}
