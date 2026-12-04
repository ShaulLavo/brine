package dispatch

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/spec"
)

func TestPlanCarriesDeliveredFileBytes(t *testing.T) {
	raw, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, []byte("\n[[files]]\npath=\"/etc/waffle-relay/relay.json\"\nsource=\"missing-on-host.json\"\n")...)
	wire, err := json.Marshal(PlanArgs{Spec: string(raw), Files: []spec.DeliveredFile{{Path: "/etc/waffle-relay/relay.json", Content: []byte(`{"port":8787}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodePlan(wire)
	if err != nil {
		t.Fatal(err)
	}
	app := value.(spec.App)
	if len(app.Files) != 1 || string(app.Files[0].Content) != `{"port":8787}` || !strings.HasPrefix(app.Files[0].SHA256, "sha256:") {
		t.Fatalf("files not resolved: %+v", app.Files)
	}
	for name, refused := range map[string]string{
		"missing field": strings.Replace(string(wire), `,"files":[{"path":"/etc/waffle-relay/relay.json","content":"eyJwb3J0Ijo4Nzg3fQ=="}]`, ``, 1),
		"extra field":   strings.Replace(string(wire), `"content":`, `"mode":"0644","content":`, 1),
		"null content":  strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `null`, 1),
		"bad base64":    strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"%%%"`, 1),
		"wrong path":    strings.Replace(string(wire), `"path":"/etc/waffle-relay/relay.json"`, `"path":"/etc/other.json"`, 1),
		"none sent":     strings.Replace(string(wire), `[{"path":"/etc/waffle-relay/relay.json","content":"eyJwb3J0Ijo4Nzg3fQ=="}]`, `[]`, 1),
		"null files":    strings.Replace(string(wire), `[{"path":"/etc/waffle-relay/relay.json","content":"eyJwb3J0Ijo4Nzg3fQ=="}]`, `null`, 1),
		"object files":  strings.Replace(string(wire), `[{"path":"/etc/waffle-relay/relay.json","content":"eyJwb3J0Ijo4Nzg3fQ=="}]`, `{}`, 1),
		"byte array":    strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `[123,34,112,111,114,116,34,58,56,55,56,55,125]`, 1),
		"unpadded":      strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"eyJwb3J0Ijo4Nzg3fQ"`, 1),
		"url base64":    strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"eyJwb3J0Ijo4Nzg3fQ-_"`, 1),
		"line feed":     strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"eyJwb3J0\nIjo4Nzg3fQ=="`, 1),
		"carriage":      strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"eyJwb3J0\r\nIjo4Nzg3fQ=="`, 1),
		"padding bits":  strings.Replace(string(wire), `"eyJwb3J0Ijo4Nzg3fQ=="`, `"eyJwb3J0Ijo4Nzg3fR=="`, 1),
	} {
		if refused == string(wire) {
			t.Fatalf("%s: replacement did not apply", name)
		}
		// Each fixture is valid JSON, so the refusal comes from the decoder.
		if !json.Valid([]byte(refused)) {
			t.Fatalf("%s: fixture is not JSON", name)
		}
		if _, err := decodePlan([]byte(refused)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	// Go's base64 decoder skips line breaks; only the canonical check refuses them.
	if _, err := base64.StdEncoding.DecodeString("eyJwb3J0\r\nIjo4Nzg3fQ=="); err != nil {
		t.Fatalf("fixture no longer exercises skipped line breaks: %v", err)
	}
}

func TestDeploymentCheckpointRefusesUndeclaredFileShapes(t *testing.T) {
	raw, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, []byte("\n[[files]]\npath=\"/etc/app.json\"\nsource=\"app.json\"\n")...)
	wire, err := json.Marshal(DeploymentCheckpointArgs{Spec: string(raw), SchemaArtifacts: []data.SchemaArtifact{}, Files: []spec.DeliveredFile{{Path: "/etc/app.json", Content: []byte("{}")}}, PlanID: "sha256:" + strings.Repeat("a", 64), Step: "release"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDeploymentCheckpointArgs(wire); err != nil {
		t.Fatalf("valid checkpoint refused: %v", err)
	}
	for name, refused := range map[string]string{
		"null files": strings.Replace(string(wire), `[{"path":"/etc/app.json","content":"e30="}]`, `null`, 1),
		"byte array": strings.Replace(string(wire), `"e30="`, `[123,125]`, 1),
	} {
		if refused == string(wire) {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := decodeDeploymentCheckpointArgs([]byte(refused)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestWireArgsAlwaysEncodeFileArrays(t *testing.T) {
	for _, value := range []any{PlanArgs{}, DeploymentCheckpointArgs{}} {
		raw, err := json.Marshal(value)
		if err != nil || !strings.Contains(string(raw), `"files":[]`) {
			t.Fatalf("encoded %s: %v", raw, err)
		}
	}
	raw, err := json.Marshal(PlanArgs{Files: []spec.DeliveredFile{{Path: "/etc/empty"}}})
	if err != nil || !strings.Contains(string(raw), `"files":[{"path":"/etc/empty","content":""}]`) {
		t.Fatalf("encoded %s: %v", raw, err)
	}
	files, err := decodeDeliveredFiles(json.RawMessage(`[{"path":"/etc/empty","content":""}]`))
	if err != nil || len(files) != 1 || len(files[0].Content) != 0 {
		t.Fatalf("empty file %+v: %v", files, err)
	}
}
