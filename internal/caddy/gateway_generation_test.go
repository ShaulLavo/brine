package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type gatewayFixtureValidator struct {
	t                     *testing.T
	root                  string
	events                []string
	candidate             string
	adapted               []byte
	adaptErr, validateErr error
	normal, gateway       int
}

func (v *gatewayFixtureValidator) Adapt(_ context.Context, path string) ([]byte, error) {
	v.events = append(v.events, "adapt")
	v.candidate = path
	if v.adapted != nil || v.adaptErr != nil {
		return v.adapted, v.adaptErr
	}
	data := readGatewayFile(v.t, path)
	line := strings.Split(string(data), "import ")[1]
	dir := strings.TrimSuffix(strings.TrimSpace(line), "/*.caddy")
	return gatewayGenerationJSON(v.t, dir), nil
}
func (v *gatewayFixtureValidator) Validate(_ context.Context, path string) error {
	v.events = append(v.events, "validate")
	v.normal++
	if v.candidate != "" && v.candidate != path {
		v.t.Fatal("candidate path changed")
	}
	return v.validateErr
}
func (v *gatewayFixtureValidator) ValidateGateway(ctx context.Context, request GatewayValidation) error {
	v.events = append(v.events, "gateway-validate")
	v.gateway++
	if request.Candidate() != v.candidate || !reflect.DeepEqual(request.Environment(), []string{"BRINE_ACME_DNS_TOKEN=" + gatewayValidationToken}) {
		v.t.Fatal("gateway validation request differs")
	}
	env := request.Environment()
	env[0] = "changed"
	if request.Environment()[0] != "BRINE_ACME_DNS_TOKEN="+gatewayValidationToken {
		v.t.Fatal("environment was borrowed")
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > commandTimeout {
		v.t.Fatal("gateway validation unbounded")
	}
	return v.validateErr
}
func (v *gatewayFixtureValidator) ReadLoaded(context.Context) ([]byte, error) {
	v.events = append(v.events, "read-loaded")
	return gatewayGenerationJSON(v.t, filepath.Join(v.root, "current")), nil
}

// Fake file selection uses captured pinned JSON, never expectedRoute. The real
// adapter is exercised separately by the opt-in sandbox test.
func gatewayGenerationJSON(t testing.TB, dir string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	_, gErr := root.Stat(GatewayFile)
	_, aErr := root.Stat("ordinary.caddy")
	fixture := "gateway-first.json"
	if aErr == nil {
		fixture = "gateway-later-app.json"
	}
	raw := gatewayGolden(t, fixture)
	if gErr == nil {
		return raw
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	server := gatewayServer(config)
	routes := server["routes"].([]any)
	server["routes"] = routes[1 : len(routes)-1]
	automation := config["apps"].(map[string]any)["tls"].(map[string]any)["automation"].(map[string]any)
	automation["policies"] = automation["policies"].([]any)[1:]
	return gatewayMarshal(t, config)
}

func gatewayManager(t *testing.T) (*Manager, string, []byte, State, *gatewayFixtureValidator, *fakeReloader) {
	t.Helper()
	m, root, _, state, _, r := setup(t)
	v := &gatewayFixtureValidator{t: t, root: root}
	m.validator = v
	main := []byte("www.example.com {\n respond \"operator fixture\"\n}\nimport " + root + "/current/*.caddy\n")
	return m, root, main, state, v, r
}

func TestGatewayGenerationPreservesCommittedSiteAcrossApps(t *testing.T) {
	m, root, main, state, v, _ := gatewayManager(t)
	first, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err != nil || first.Outcome != Applied {
		t.Fatal(first, err)
	}
	if !reflect.DeepEqual(v.events, []string{"adapt", "gateway-validate", "read-loaded"}) {
		t.Fatal(v.events)
	}
	v.events = nil
	second, err := m.Apply(t.Context(), main, first.Next, Put(gatewayOrdinary(t)))
	if err != nil || second.Outcome != Applied {
		t.Fatal(second, err)
	}
	for _, generation := range []string{"gen-1", "gen-2"} {
		raw := readGatewayFile(t, filepath.Join(root, generation, GatewayFile))
		if !bytes.Equal(raw, gatewayGolden(t, "gateway.caddy")) {
			t.Fatal("gateway bytes changed")
		}
	}
	third, err := m.Apply(t.Context(), main, second.Next, Remove("ordinary"))
	if err != nil || third.Outcome != Applied || v.normal != 0 || v.gateway != 3 {
		t.Fatal(third, err, v)
	}
	if err := m.SettleWithdrawal(t.Context(), main, second.Next, third.Next, "ordinary"); err != nil {
		t.Fatal("withdrawal reconciliation omitted gateway", err)
	}
	if err := m.VerifyLoaded(t.Context(), third.Next); err != nil {
		t.Fatal(err)
	}
	removed, err := m.Apply(t.Context(), main, third.Next, RemoveGateway())
	if err != nil || removed.Outcome != Applied || len(removed.Next.Files) != 0 || v.normal != 1 {
		t.Fatal(removed, err)
	}
}

func TestGatewayMissingManifestAndDriftRefuse(t *testing.T) {
	m, root, main, state, _, r := gatewayManager(t)
	first, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	missing := first.Next
	missing.Sites = nil
	before := diskImage(t, root)
	if _, err := m.Apply(t.Context(), main, missing, Put(gatewayOrdinary(t))); err == nil {
		t.Fatal("missing committed gateway accepted")
	}
	if !equalDisk(before, diskImage(t, root)) || r.calls != 1 {
		t.Fatal("missing manifest changed host")
	}
	if _, err := m.Apply(t.Context(), main, first.Next, Remove(gatewayName)); err == nil {
		t.Fatal("ordinary remove forged gateway change")
	}
	if err := os.WriteFile(filepath.Join(root, "gen-1", GatewayFile), []byte("drift\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.CheckDrift(first.Next); err == nil {
		t.Fatal("gateway drift accepted")
	}
	if _, err := m.Apply(t.Context(), main, first.Next, Put(gatewayOrdinary(t))); err == nil {
		t.Fatal("gateway drift published")
	}
	if r.calls != 1 {
		t.Fatal("reload after drift")
	}
}

func TestGatewayReloadFailureRollsBackAndUnknownFences(t *testing.T) {
	for _, failure := range []error{errors.New("reload failed"), context.DeadlineExceeded} {
		gatewayReloadControl(t, failure)
	}
}
func gatewayReloadControl(t *testing.T, failure error) {
	t.Helper()
	m, root, main, state, v, r := gatewayManager(t)
	first, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	r.errors = []error{nil, failure, nil}
	result, err := m.Apply(t.Context(), main, first.Next, Put(gatewayOrdinary(t)))
	if err == nil {
		t.Fatal("reload failure accepted")
	}
	if errors.Is(failure, context.DeadlineExceeded) {
		if result.Outcome != Unknown {
			t.Fatal(result)
		}
		if _, err := m.Observe(); err == nil {
			t.Fatal("unknown did not fence")
		}
		return
	}
	if result.Outcome != RolledBack || v.gateway != 2 || r.calls != 3 {
		t.Fatal(result, v, r)
	}
	requireCurrent(t, root, "gen-1")
	if err := m.VerifyLoaded(t.Context(), first.Next); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayRestoreUsesScopedValidation(t *testing.T) {
	m, root, main, state, v, _ := gatewayManager(t)
	first, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Apply(t.Context(), main, first.Next, Put(gatewayOrdinary(t)))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Restore(t.Context(), main, second.Next, first.Next); err != nil {
		t.Fatal(err)
	}
	if v.gateway != 3 || v.normal != 0 {
		t.Fatal("restore omitted scoped validator", v)
	}
	requireCurrent(t, root, "gen-1")
}

func TestGatewayValidationChecksBeforeNonsecretProvision(t *testing.T) {
	sites := map[string]Site{GatewayFile: gatewayFixture(t)}
	v := &gatewayFixtureValidator{t: t, adapted: gatewayGolden(t, "gateway-first.json")}
	m := &Manager{validator: v}
	if err := m.validateCandidate(t.Context(), "/candidate", sites, nil, commandTimeout, nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v.events, []string{"adapt", "gateway-validate"}) {
		t.Fatal(v.events)
	}
	v.events = nil
	config := gatewayConfig(t)
	config["unrelated"] = "{env.BRINE_ACME_DNS_TOKEN}"
	v.adapted = gatewayMarshal(t, config)
	if err := m.validateCandidate(t.Context(), "/candidate", sites, nil, commandTimeout, nil); err == nil {
		t.Fatal("leaky candidate validated")
	}
	if !reflect.DeepEqual(v.events, []string{"adapt"}) || v.gateway != 1 {
		t.Fatal("nonsecret supplied before semantic refusal", v)
	}
	v.adapted = gatewayGolden(t, "gateway-first.json")
	v.events = nil
	v.validateErr = context.Canceled
	if err := m.validateCandidate(t.Context(), "/candidate", sites, nil, commandTimeout, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestGatewayMissingValidationAndReadbackPortsRefuse(t *testing.T) {
	m, root, main, state, v, r := setup(t)
	v.adapted = gatewayGolden(t, "gateway-first.json")
	result, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err == nil || result.Outcome != Unchanged || len(v.paths) != 0 || r.calls != 0 {
		t.Fatal(result, err)
	}
	requireCurrent(t, root, "gen-0")
	if err := m.verifyLoaded(t.Context(), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
		t.Fatal("gateway skipped loaded readback")
	}
}

func TestGatewayValidationKeepsOrdinaryCallOrder(t *testing.T) {
	v := &gatewayFixtureValidator{t: t, adapted: []byte(adaptedGolden)}
	m := &Manager{validator: v}
	if err := m.validateCandidate(t.Context(), "/candidate", map[string]Site{"hello.caddy": fixtureSite(t)}, nil, commandTimeout, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(v.events, []string{"validate", "adapt"}) || v.gateway != 0 {
		t.Fatal(v.events)
	}
}
