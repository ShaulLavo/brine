package policy

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/spec"
)

func dropsFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/drops.toml")
	if err != nil {
		t.Fatal(err)
	}
	return append(fixture(t), raw...)
}

func parseDrops(t *testing.T, raw []byte) Policy {
	t.Helper()
	p, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func requireDropRefusal(t *testing.T, raw []byte, field string) {
	t.Helper()
	p, err := Parse(raw)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Field != field || refusal.Category() != 4 || !reflect.DeepEqual(p, Policy{}) {
		t.Fatalf("want refusal at %s with zero policy; got %v", field, err)
	}
	if strings.Contains(err.Error(), "do-not-echo") {
		t.Fatal("refusal leaked input")
	}
}

func TestDropsLegacySnapshot(t *testing.T) {
	p := parseDrops(t, fixture(t))
	d, err := Normalize(app(t), p)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := d.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if p.Hash() != "sha256:eb32b3aa89192fadf5a7c825d778499bb43669548be2c5ba7dff4ea3085bdc35" {
		t.Fatal("policy without drops changed hash", p.Hash())
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != "sha256:c0ccabe2b2cc5063f41ad239fa1e71687c963883714506d63e9af3d721c2520b" {
		t.Fatal("policy without drops changed desired bytes")
	}
}

func TestDropsTableParses(t *testing.T) {
	p := parseDrops(t, dropsFixture(t))
	desired, err := Normalize(app(t), p)
	if err != nil || desired.PolicyHash != p.Hash() {
		t.Fatal("outside app did not normalize", err)
	}
	raw, err := p.CanonicalBytes()
	if err != nil || !bytes.Contains(raw, []byte(`"drops":`)) {
		t.Fatal("table omitted from canonical policy", err)
	}
	if p.Hash() == parseDrops(t, fixture(t)).Hash() {
		t.Fatal("drops omitted from policy hash")
	}
}

func TestDropsGrantNamespace(t *testing.T) {
	for _, domain := range []string{"*.drops.example.test", "brine.drops.example.test", "demo.drops.example.test", "www.drops.example.test", "status.drops.example.test", "DeMo.DROPS.EXAMPLE.TEST", "*.example.test"} {
		t.Run(domain, func(t *testing.T) {
			raw := bytes.Replace(dropsFixture(t), []byte("other.example.net"), []byte(domain), 1)
			requireDropRefusal(t, raw, "allowed_domains")
		})
	}
}

func TestDropsDomainAliasesAlreadyRefuse(t *testing.T) {
	// The pre-U3 parser already refuses DNS root dots. Do not claim a new gap.
	for _, domain := range []string{"demo.drops.example.test.", "BRINE.DROPS.EXAMPLE.TEST.", "*.drops.example.test."} {
		t.Run(domain, func(t *testing.T) {
			raw := bytes.Replace(dropsFixture(t), []byte("other.example.net"), []byte(domain), 1)
			requireDropRefusal(t, raw, "allowed_domains")
		})
	}
}

func TestDropsOutsideNamespace(t *testing.T) {
	for _, domain := range []string{"drops.example.test", "nested.demo.drops.example.test", "*.nested.drops.example.test", "demo.notdrops.example.test", "demo.drops.example.test.evil.test"} {
		t.Run(domain, func(t *testing.T) {
			raw := bytes.Replace(dropsFixture(t), []byte("other.example.net"), []byte(domain), 1)
			parseDrops(t, raw)
		})
	}
}

func TestDropsNormalizeHandEditedGrant(t *testing.T) {
	for _, domain := range []string{"demo.drops.example.test", "DEMO.DROPS.EXAMPLE.TEST", "demo.drops.example.test.", "brine.drops.example.test", "www.drops.example.test", "status.drops.example.test"} {
		t.Run(domain, func(t *testing.T) { checkDropNormalizedRefusal(t, domain, false) })
	}
	t.Run("managed app", func(t *testing.T) { checkDropNormalizedRefusal(t, "demo.drops.example.test", true) })
}

func checkDropNormalizedRefusal(t *testing.T, domain string, managed bool) {
	t.Helper()
	p := parseDrops(t, dropsFixture(t))
	a := app(t)
	if managed {
		a, _ = managedInputs(t, true)
		base, err := os.ReadFile("testdata/managed-operator.toml")
		if err != nil {
			t.Fatal(err)
		}
		table, err := os.ReadFile("testdata/drops.toml")
		if err != nil {
			t.Fatal(err)
		}
		p = parseDrops(t, append(base, table...))
	}
	// Hand-edit a real loaded grant. Normalize must still enforce the namespace,
	// including the managed-app branch and public Go values with DNS aliases.
	p.config.AllowedDomains = []string{"*.drops.example.test", domain}
	a.Domains = []spec.Domain{spec.Domain(domain)}
	desired, err := Normalize(a, p)
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Code != "policy.drop_namespace_reserved" || refusal.Field != "domains" || !reflect.DeepEqual(desired, Desired{}) {
		t.Fatalf("namespace app produced %v, %v", desired, err)
	}
}

func TestDropsPortOverlaps(t *testing.T) {
	for _, tc := range []struct{ name, before, after, prefix, field string }{
		{"same listeners", "view_port = 21991", "view_port = 21990", "", "drops.view_port"},
		{"view app range", "view_port = 21991", "view_port = 20000", "", "drops.view_port"},
		{"manage app range", "manage_port = 21990", "manage_port = 20999", "", "drops.manage_port"},
		{"view Caddy", "view_port = 21991", "view_port = 8443", "caddy_port = 8443\n", "drops.view_port"},
		{"manage Caddy", "manage_port = 21990", "manage_port = 8443", "caddy_port = 8443\n", "drops.manage_port"},
		{"view Caddy admin", "view_port = 21991", "view_port = 2019", "", "drops.view_port"},
		{"privileged", "view_port = 21991", "view_port = 443", "", "drops.view_port"},
		{"view UDP", "view_port = 21991", "view_port = 4433", "", "drops.view_port"},
		{"manage UDP", "manage_port = 21990", "manage_port = 4434", "", "drops.manage_port"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkDropPortRefusal(t, tc.before, tc.after, tc.prefix, tc.field) })
	}
}

func checkDropPortRefusal(t *testing.T, before, after, prefix, field string) {
	t.Helper()
	raw := append([]byte(prefix), dropsFixture(t)...)
	raw = append(raw, []byte(`
[[udp_grants]]
app = "hello"
exposure = "public"
bind_address = "192.0.2.10"
client_address = "relay.example.test"
host_ports = { min = 4433, max = 4434 }
`)...)
	requireDropRefusal(t, bytes.Replace(raw, []byte(before), []byte(after), 1), field)
}

func TestDropsRootOverlaps(t *testing.T) {
	for _, root := range []string{"/srv/brine/data", "/srv/brine", "/srv/brine/data/drops", "/home/brine/.local/state/brine", "/home/brine/.local/state", "/home/brine/.local/state/brine/archives", "/home/brine/.local/state/brine/archives/some-app"} {
		t.Run(root, func(t *testing.T) {
			raw := bytes.Replace(dropsFixture(t), []byte("/home/brine/.local/state/brine-drops"), []byte(root), 1)
			requireDropRefusal(t, raw, "drops.root")
		})
	}
	for _, root := range []string{"/srv/brine/data-drops", "/home/brine/.local/state/brine-drops", "/srv/drop-payloads"} {
		t.Run(root, func(t *testing.T) {
			raw := bytes.Replace(dropsFixture(t), []byte("/home/brine/.local/state/brine-drops"), []byte(root), 1)
			parseDrops(t, raw)
		})
	}
}

func TestDropsLimits(t *testing.T) {
	for _, key := range []string{"max_input_bytes", "max_expanded_bytes", "max_files", "max_live", "max_total_bytes", "max_total_inodes", "reserve_free_bytes", "reserve_free_inodes"} {
		t.Run(key, func(t *testing.T) { checkDropLimitRefusals(t, key) })
	}
	for _, key := range []string{"max_input_bytes", "max_expanded_bytes", "max_files"} {
		t.Run(key+" ceiling", func(t *testing.T) { checkDropCeilingRefusal(t, key) })
	}
}

func replaceDropValue(t *testing.T, raw []byte, key, value string) []byte {
	t.Helper()
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, key+" = ") {
			lines[i] = key + " = " + value
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func checkDropLimitRefusals(t *testing.T, key string) {
	t.Helper()
	for _, value := range []string{"0", "-1", "9223372036854775808"} {
		raw := replaceDropValue(t, dropsFixture(t), key, value)
		_, err := Parse(raw)
		if err == nil {
			t.Fatalf("accepted %s = %s", key, value)
		}
	}
	parseDrops(t, replaceDropValue(t, dropsFixture(t), key, "1"))
}

func checkDropCeilingRefusal(t *testing.T, key string) {
	t.Helper()
	value := "67108865"
	if key == "max_files" {
		value = "10001"
	}
	requireDropRefusal(t, replaceDropValue(t, dropsFixture(t), key, value), "drops."+key)
}

func TestDropsInvalidFields(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"zone", `"localhost"`}, {"zone", `"DROPS.example.test"`}, {"zone", `"drops.example.test."`}, {"zone", `"192.0.2.1"`}, {"zone", `"xn--abc.example.test"`},
		{"tls", `"on-demand"`}, {"tls", `""`},
		{"root", `"/"`}, {"root", `"relative"`}, {"root", `"/srv/../do-not-echo"`}, {"root", `"/srv//do-not-echo"`}, {"root", `"/srv/with space"`},
		{"reserved_labels", `["Status"]`}, {"reserved_labels", `["x.y"]`}, {"reserved_labels", `["xn--abc"]`},
		{"view_port", "0"}, {"manage_port", "0"},
		{"ttl", `"0s"`}, {"ttl", `"-1h"`}, {"ttl", `"do-not-echo"`}, {"ttl", `"999999999999999h"`},
		{"share_ttl_max", `"0s"`}, {"share_ttl_max", `"168h1ns"`}, {"public_enabled", "true"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			requireDropRefusal(t, replaceDropValue(t, dropsFixture(t), tc.key, tc.value), "drops."+tc.key)
		})
	}
}

func TestDropsStrictKeys(t *testing.T) {
	for _, extra := range []string{`exempt_labels = []`, `exempt_labels = ["status"]`, `Enabled = true`, `unknown = "do-not-echo"`} {
		t.Run(extra, func(t *testing.T) {
			requireDropRefusal(t, append(dropsFixture(t), []byte(extra+"\n")...), "$")
		})
	}
	requireDropRefusal(t, append([]byte("drops = []\n"), fixture(t)...), "$")
}

func TestDropsDefaultsAndDetachedSettings(t *testing.T) {
	full := parseDrops(t, dropsFixture(t))
	minimal := parseDrops(t, append(fixture(t), []byte("[drops]\nenabled=true\nzone=\"drops.example.test\"\nreserved_labels=[\"status\"]\n")...))
	if full.Hash() != minimal.Hash() {
		t.Fatal("omitted settings differ from explicit defaults")
	}
	d, ok := minimal.Drops()
	if !ok || !d.Enabled || d.PublicEnabled || d.ViewPort != 21991 || d.ManagePort != 21990 || d.TTL != "24h0m0s" || d.ShareTTLMax != "168h0m0s" {
		t.Fatal("defaults missing", d)
	}
	d.ReservedLabels[0] = "changed"
	again, _ := minimal.Drops()
	if again.ReservedLabels[0] != "status" || minimal.Hash() != full.Hash() {
		t.Fatal("settings alias private policy")
	}
	for _, p := range []Policy{{}, parseDrops(t, fixture(t))} {
		empty, present := p.Drops()
		if present || !reflect.DeepEqual(empty, DropsPolicy{}) {
			t.Fatal("absent table fabricated settings")
		}
	}
}

func TestDropsCanonicalSettings(t *testing.T) {
	p := parseDrops(t, dropsFixture(t))
	raw := replaceDropValue(t, dropsFixture(t), "reserved_labels", `["status", "health", "status"]`)
	q := parseDrops(t, raw)
	raw = replaceDropValue(t, raw, "reserved_labels", `["health", "status"]`)
	raw = replaceDropValue(t, raw, "ttl", `"1440m"`)
	raw = replaceDropValue(t, raw, "share_ttl_max", `"10080m"`)
	if q.Hash() != parseDrops(t, raw).Hash() {
		t.Fatal("equivalent settings differ")
	}
	d, _ := q.Drops()
	if !reflect.DeepEqual(d.ReservedLabels, []string{"health", "status"}) {
		t.Fatal("labels not canonical")
	}
	if p.Hash() == q.Hash() {
		t.Fatal("reserved label omitted from hash")
	}
}

func TestDropsPermissionEditsRejoinPolicy(t *testing.T) {
	p := parseDrops(t, dropsFixture(t))
	// Permission actions already refuse wildcard grants; loaded wildcard policies
	// are covered separately by TestDropsGrantNamespace.
	for _, domain := range []string{"demo.drops.example.test", "brine.drops.example.test"} {
		t.Run(domain, func(t *testing.T) { checkDropPermissionRefusal(t, p, domain) })
	}
	after, encoded, err := p.EditPermissions([]PermissionAction{{Kind: AllowDomain, Domain: "www.outside.test"}})
	if err != nil {
		t.Fatal(err)
	}
	roundTrip := parseDrops(t, encoded)
	before, _ := p.Drops()
	got, _ := roundTrip.Drops()
	if !reflect.DeepEqual(got, before) || roundTrip.Hash() != after.Hash() {
		t.Fatal("permission edit changed drops settings")
	}
}

func checkDropPermissionRefusal(t *testing.T, p Policy, domain string) {
	t.Helper()
	next, raw, err := p.EditPermissions([]PermissionAction{{Kind: AllowDomain, Domain: domain}})
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Field != "allowed_domains" || raw != nil || !reflect.DeepEqual(next, Policy{}) {
		t.Fatal("permission edit bypassed policy", err)
	}
}

func TestDropsDisabledStillReservesConfiguredNamespace(t *testing.T) {
	raw := replaceDropValue(t, dropsFixture(t), "enabled", "false")
	p := parseDrops(t, raw)
	d, present := p.Drops()
	if !present || d.Enabled {
		t.Fatal("disabled table lost")
	}
	raw = bytes.Replace(raw, []byte("other.example.net"), []byte("demo.drops.example.test"), 1)
	requireDropRefusal(t, raw, "allowed_domains")
	requireDropRefusal(t, replaceDropValue(t, dropsFixture(t), "zone", `""`), "drops.zone")
}
