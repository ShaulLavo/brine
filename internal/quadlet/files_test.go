package quadlet

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

const relayConfig = `{"listen":{"host":"0.0.0.0","port":8787}}`

func withFile(d policy.Desired, path, content string) policy.Desired {
	d.Files = append(d.Files, policy.File{Path: path, SHA256: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))), Content: []byte(content)})
	return d
}

func buildPlan(t *testing.T, d policy.Desired) plan.Plan {
	t.Helper()
	raw, err := os.ReadFile("../target/testdata/ready-arm64.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := target.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Build(plan.Input{Desired: d, Snapshot: snapshot, Image: plan.Image{ManifestDigest: target.Observation[string]{Status: target.Unknown}, Digest: "sha256:" + strings.Repeat("a", 64), Platform: target.Platform{OS: "linux", Arch: "arm64"}}, State: plan.BrineState{Target: snapshot.Identity, Generation: *snapshot.Generation.Value, Releases: []plan.CurrentRelease{}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != plan.Create {
		t.Fatalf("fixture plan kind %s", p.Kind)
	}
	return p
}

func TestRenderMountsDeliveredFilesReadOnly(t *testing.T) {
	d, _ := fixture(t)
	d = withFile(d, "/etc/waffle-relay/relay.json", relayConfig)
	u, err := Render(d, bind(t, d), manifest())
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Volume=/home/brine/.local/share/brine/files/hello/%x:/etc/waffle-relay/relay.json:ro\n", sha256.Sum256([]byte(relayConfig)))
	if !strings.Contains(string(u.Bytes()), want) {
		t.Fatalf("missing read-only file mount:\n%s", u.Bytes())
	}
}

func TestRenderRefusesForgedFiles(t *testing.T) {
	d, _ := fixture(t)
	for name, mutate := range map[string]func(*policy.File){
		"digest":   func(f *policy.File) { f.Content = []byte("{}") },
		"path":     func(f *policy.File) { f.Path = "/etc/a:b" },
		"reserved": func(f *policy.File) { f.Path = "/run/secrets/x" },
		"key": func(f *policy.File) {
			f.Content = []byte("-----BEGIN RSA PRIVATE KEY-----")
			f.SHA256 = digest(f.Content)
		},
	} {
		t.Run(name, func(t *testing.T) {
			forged := withFile(d, "/etc/app.json", relayConfig)
			mutate(&forged.Files[0])
			if _, err := Render(forged, bind(t, forged), manifest()); err == nil {
				t.Fatal("rendered a forged file")
			}
		})
	}
}

func TestPlanKeepsFileDigestsNotContent(t *testing.T) {
	d, _ := fixture(t)
	d = withFile(d, "/etc/waffle-relay/relay.json", relayConfig)
	p := buildPlan(t, d)
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(base64.StdEncoding.EncodeToString([]byte(relayConfig)))) || bytes.Contains(encoded, []byte("8787")) {
		t.Fatal("plan retained file content")
	}
	if !bytes.Contains(encoded, []byte(d.Files[0].SHA256)) {
		t.Fatal("plan lost the file digest")
	}
	for _, change := range p.Changes {
		if change.Quadlet == nil {
			continue
		}
		if _, err := Render(change.Quadlet.Desired, p, manifest()); err == nil {
			t.Fatal("rendered from a plan payload without file content")
		}
	}
	if _, err := Render(d, p, manifest()); err != nil {
		t.Fatal(err)
	}
	if p.Diff == nil || len(p.Diff.Files) != 1 || p.Diff.Files[0].From != nil || *p.Diff.Files[0].To != d.Files[0].SHA256 {
		t.Fatalf("diff files: %+v", p.Diff)
	}
}

func TestFileContentChangesEveryHash(t *testing.T) {
	d, _ := fixture(t)
	without := buildPlan(t, d)
	raw, err := d.CanonicalBytes()
	if err != nil || bytes.Contains(raw, []byte(`"files"`)) {
		t.Fatalf("desired without files must keep its canonical bytes: %s %v", raw, err)
	}
	first := buildPlan(t, withFile(d, "/etc/app.json", `{"a":1}`))
	second := buildPlan(t, withFile(d, "/etc/app.json", `{"a":2}`))
	moved := buildPlan(t, withFile(d, "/etc/other.json", `{"a":1}`))
	again := buildPlan(t, withFile(d, "/etc/app.json", `{"a":1}`))
	if first.Hash != again.Hash || first.DesiredHash != again.DesiredHash {
		t.Fatal("identical files produced different plans")
	}
	for name, other := range map[string]plan.Plan{"without": without, "content": second, "path": moved} {
		if other.Hash == first.Hash || other.DesiredHash == first.DesiredHash || other.ConfigHash == first.ConfigHash {
			t.Fatalf("%s change did not change plan, desired and config hashes", name)
		}
	}
}
