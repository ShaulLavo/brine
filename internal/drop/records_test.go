package drop

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testHash() string               { return "sha256:" + strings.Repeat("a", 64) }
func testIncarnation() IncarnationID { return IncarnationID("d" + strings.Repeat("a", 26)) }
func testGrant() GrantID             { return GrantID("g" + strings.Repeat("a", 26)) }

func planFixture(t *testing.T, action Action) Plan {
	t.Helper()
	now := lifetimeFixture().Lifetime.CreatedAt
	p := Plan{Action: action, Incarnation: testIncarnation(), Name: "demo", GatewayRevision: testHash(), ResourceClass: DropLocal, StateVersion: 1, PolicyHash: testHash(), Origin: CLI, Requester: "deploy:" + strings.Repeat("a", 64), TargetHash: testHash(), CreatedAt: now, ExpiresAt: now.Add(PlanTTL)}
	switch action {
	case Create:
		p.TreeDigest = testHash()
		p.Payload.Create = &CreateInput{UploadID: "Op_prepare-1", PreparationDigest: testHash(), TokenSHA256: testHash()}
	case Share:
		p.Payload.Share = &ShareInput{TokenSHA256: testHash(), GrantTTL: 24 * time.Hour}
	case RevokeShare:
		p.Payload.RevokeShare = &RevokeShareInput{GrantID: testGrant()}
	case ReapUpload:
		p.Name = ""
		p.Incarnation = ""
		p.StateVersion = 0
		p.Payload.ReapUpload = &ReapUploadInput{UploadID: "Op_prepare-1"}
	case GatewayEnable, GatewayDisable:
		p.Name = ""
		p.Incarnation = ""
		p.StateVersion = 0
		p.ResourceClass = GlobalGateway
		p.Payload.Gateway = &GatewayInput{Revision: testHash(), ConfigDigest: testHash()}
	}
	p, err := NewPlan(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func manifestFixture() Manifest {
	return Manifest{SchemaVersion: 1, Generation: 1, Zone: "example.test", Entries: []Entry{{Name: "demo", Incarnation: testIncarnation(), Kind: Static, Visibility: Private, Lifetime: lifetimeFixture().Lifetime, Grants: []Grant{}, OwnerGrants: []Grant{{ID: testGrant(), TokenSHA256: testHash(), ExpiresAt: lifetimeFixture().Lifetime.CreatedAt.Add(time.Minute)}}}}}
}

func receiptFixture(t *testing.T, action Action) Receipt {
	t.Helper()
	p := planFixture(t, action)
	r := Receipt{OperationID: "Op_apply-1", PlanID: p.ID, AttemptOperationID: "Op_apply-1", Action: action, Incarnation: p.Incarnation, Name: p.Name, State: Live, Visibility: Private, ManifestGeneration: 1}
	expires := p.CreatedAt.Add(24 * time.Hour)
	r.ExpiresAt = &expires
	if action == Share {
		r.GrantID = "gaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	if action == Keep {
		r.ExpiresAt = nil
	}
	if action == Delete || action == TTLDispose {
		r.State = Disposed
		r.ExpiresAt = nil
	}
	if action == Publish {
		r.Visibility = Public
	}
	if action == GatewayEnable || action == GatewayDisable || action == ReapUpload {
		r.State = ""
		r.Visibility = ""
		r.ExpiresAt = nil
	}
	return r
}

func TestPlansRoundTripAndBindCanonicalInputs(t *testing.T) {
	actions := []Action{Create, Share, RevokeShare, Keep, Expire, Delete, Publish, ReapUpload, TTLDispose, GatewayEnable, GatewayDisable}
	for _, action := range actions {
		roundTripPlan(t, action)
	}
	p := planFixture(t, Create)
	p.Payload.Create.SPA = true
	if _, err := json.Marshal(p); err == nil {
		t.Fatal("changed payload retained old ID")
	}
	p = planFixture(t, Keep)
	p.ResourceClass = GlobalGateway
	if _, err := NewPlan(p); err == nil {
		t.Fatal("local action claimed global scope")
	}
	p = planFixture(t, Keep)
	p.ExpiresAt = p.ExpiresAt.Add(time.Nanosecond)
	if _, err := NewPlan(p); err == nil {
		t.Fatal("plan TTL changed")
	}
}

func roundTripPlan(t *testing.T, action Action) {
	t.Helper()
	p := planFixture(t, action)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("requester")) {
		t.Fatal("requester is not request JSON")
	}
	got, err := DecodePlan(raw, p.Requester)
	if err != nil || got.ID != p.ID {
		t.Fatalf("%s: %v", action, err)
	}
	if _, err := DecodePlan(raw, "foreign"); err == nil {
		t.Fatal("cross-requester plan")
	}
	again, err := json.Marshal(got)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatalf("noncanonical %s %v", action, err)
	}
	r := receiptFixture(t, action)
	receipt, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("receipt %s: %v", action, err)
	}
	if _, err := DecodeReceipt(receipt); err != nil {
		t.Fatalf("receipt %s: %v", action, err)
	}
}

func TestStrictBoundedRecordJSON(t *testing.T) {
	p := planFixture(t, Create)
	plan, _ := json.Marshal(p)
	manifest, _ := json.Marshal(manifestFixture())
	receipt, _ := json.Marshal(receiptFixture(t, Create))
	strictRecordCases(t, plan, func(b []byte) error { _, err := DecodePlan(b, p.Requester); return err })
	strictRecordCases(t, manifest, func(b []byte) error { _, err := DecodeManifest(b, 1); return err })
	strictRecordCases(t, receipt, func(b []byte) error { _, err := DecodeReceipt(b); return err })
	bad := bytes.Replace(plan, []byte(`"keep":false`), []byte(`"keep":null`), 1)
	if _, err := DecodePlan(bad, p.Requester); err == nil {
		t.Fatal("nested null")
	}
	bad = bytes.Replace(manifest, []byte(`"pinned":false`), []byte(`"pinned":false,"pinned":false`), 1)
	if _, err := DecodeManifest(bad, 1); err == nil {
		t.Fatal("nested duplicate")
	}
	bad = bytes.Replace(manifest, []byte(`"window_start":`), []byte(`"last_visit":"2026-11-06T10:00:00Z","window_start":`), 1)
	if _, err := DecodeManifest(bad, 1); err == nil {
		t.Fatal("manifest invented authoritative visit")
	}
	bad = bytes.Replace(plan, []byte(`"spa":false`), []byte(`"spa":false,"share":{"token_sha256":"x","grant_ttl":1}`), 1)
	if _, err := DecodePlan(bad, p.Requester); err == nil {
		t.Fatal("cross-action payload")
	}
}

func strictRecordCases(t *testing.T, raw []byte, decode func([]byte) error) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		rejectFieldVariants(t, raw, name, fields, decode)
	}
	for _, bad := range [][]byte{[]byte("null"), append(bytes.Clone(raw), []byte(` {}`)...), append([]byte(`{"unknown":1,`), raw[1:]...), bytes.Repeat([]byte(" "), MaxManifestBytes+1)} {
		if decode(bad) == nil {
			t.Fatal("accepted malformed/oversized record")
		}
	}
}

func rejectFieldVariants(t *testing.T, raw []byte, name string, fields map[string]json.RawMessage, decode func([]byte) error) {
	t.Helper()
	duplicate := append([]byte(`{"`+name+`":`+string(fields[name])+`,`), raw[1:]...)
	if decode(duplicate) == nil {
		t.Fatalf("duplicate %s", name)
	}
	clone := make(map[string]json.RawMessage, len(fields))
	for key, value := range fields {
		clone[key] = value
	}
	clone[name] = json.RawMessage(`null`)
	null, _ := json.Marshal(clone)
	if decode(null) == nil {
		t.Fatalf("null %s", name)
	}
}

func TestManifestLimitsAndGrantRoles(t *testing.T) {
	m := manifestFixture()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeManifest(raw, 0); err == nil {
		t.Fatal("entry quota")
	}
	m.Entries[0].Grants = append(m.Entries[0].Grants, m.Entries[0].OwnerGrants[0])
	if _, err := json.Marshal(m); err == nil {
		t.Fatal("cross-role credential")
	}
	m = manifestFixture()
	m.Entries = append(m.Entries, m.Entries[0])
	if _, err := json.Marshal(m); err == nil {
		t.Fatal("duplicate entries")
	}
	m = manifestFixture()
	m.Entries[0].Kind = "server"
	if _, err := json.Marshal(m); err == nil {
		t.Fatal("server without runtime joins")
	}
	m = manifestFixture()
	m.Entries[0].Name = "brine"
	if _, err := json.Marshal(m); err == nil {
		t.Fatal("management host became content")
	}
}

func TestReceiptRecoveryJoins(t *testing.T) {
	initial := receiptFixture(t, Create)
	first := initial
	first.OperationID = "Op_resolver-1"
	first.RecoveryOf = initial.OperationID
	successor := first
	successor.OperationID = "Op_resolver-2"
	successor.RecoveryOf = first.OperationID
	for _, r := range []Receipt{initial, first, successor} {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeReceipt(raw)
		if err != nil || decoded.OperationID != r.OperationID || decoded.AttemptOperationID != initial.OperationID || decoded.RecoveryOf != r.RecoveryOf {
			t.Fatalf("lost family identity: %+v %v", r, err)
		}
	}
	wrong := successor
	wrong.RecoveryOf = wrong.OperationID
	if _, err := json.Marshal(wrong); err == nil {
		t.Fatal("self resolution")
	}
	wrong = successor
	wrong.RecoveryOf = ""
	if _, err := json.Marshal(wrong); err == nil {
		t.Fatal("initial task with another family's ID")
	}
	wrong = successor
	wrong.AttemptOperationID = wrong.OperationID
	if _, err := json.Marshal(wrong); err == nil {
		t.Fatal("resolver replaced stable family ID")
	}
}
