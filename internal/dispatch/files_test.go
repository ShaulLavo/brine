package dispatch

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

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
	} {
		if refused == string(wire) {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := decodePlan([]byte(refused)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
