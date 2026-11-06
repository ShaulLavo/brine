package drop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestPlanRequestClosedActionFields(t *testing.T) {
	good := `{"action":"create","upload_id":"Op_1-prepare","keep":false,"spa":false,"token_sha256":"` + testHash() + `"}`
	var request PlanRequest
	if err := json.Unmarshal([]byte(good), &request); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	strictRecordCases(t, raw, func(raw []byte) error { var r PlanRequest; return json.Unmarshal(raw, &r) })
	for _, extra := range []string{`"incarnation":"` + string(testIncarnation()) + `"`, `"grant_ttl":0`, `"requester":"deploy:x"`, `"name":null`, `"keep":false`, `"Action":"delete"`} {
		bad := append([]byte("{"+extra+","), []byte(good)[1:]...)
		if json.Unmarshal(bad, &request) == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
	request = PlanRequest{Action: Delete, Name: "demo", Incarnation: testIncarnation(), Keep: true}
	if _, err := json.Marshal(request); err == nil {
		t.Fatal("cross-action false/true field")
	}
	request = PlanRequest{Action: Share, Name: "demo", Incarnation: testIncarnation(), TokenSHA256: testHash(), GrantTTL: 169 * time.Hour}
	if _, err := json.Marshal(request); err == nil {
		t.Fatal("unbounded share TTL")
	}
}

func TestGrantAndUploadIdentityGrammar(t *testing.T) {
	g, err := NewGrantID(bytes.NewReader(bytes.Repeat([]byte{255}, 16)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseGrantID(string(g)); err != nil || got != g {
		t.Fatal("grant round trip")
	}
	if _, err := NewGrantID(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Fatal("grant entropy error", err)
	}
	if _, err := NewIncarnation(bytes.NewReader(make([]byte, 15))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("short incarnation entropy", err)
	}
	for _, raw := range []string{"a", "Op_prepare-1", strings.Repeat("X", 128)} {
		if _, err := ParseUploadID(raw); err != nil {
			t.Fatalf("operation grammar %q", raw)
		}
	}
	for _, raw := range []string{"", "-a", "../x", "a/b", strings.Repeat("a", 129)} {
		if _, err := ParseUploadID(raw); err == nil {
			t.Fatalf("unsafe upload ID %q", raw)
		}
	}
}

func TestNamespaceOwnsReservedLabelsAndNoGeneratedBias(t *testing.T) {
	reserved := []string{"fixture"}
	ns, err := NewNamespace("example.test", reserved)
	if err != nil {
		t.Fatal(err)
	}
	reserved[0] = "changed"
	if _, err := ns.Custom("fixture", func(Name) bool { return false }); err == nil {
		t.Fatal("borrowed additions mutated namespace")
	}
	ch, err := randomSymbol(bytes.NewReader([]byte{248, 255, 247}))
	if err != nil || ch != Alphabet[30] {
		t.Fatal("rejection sampling", ch, err)
	}
}

func TestLifetimeClockOnceMonotoneAndPinnedDisposal(t *testing.T) {
	s := lifetimeFixture()
	count := 0
	clock := func() time.Time { count++; return s.Lifetime.CreatedAt.Add(time.Hour) }
	renewed, err := s.Renew(qualifyingVisit(), clock)
	if err != nil || count != 1 {
		t.Fatal("non-atomic time observation", count, err)
	}
	backwards := func() time.Time { return s.Lifetime.CreatedAt }
	again, err := renewed.Renew(qualifyingVisit(), backwards)
	if err != nil || !again.LastVisit.Equal(renewed.LastVisit) {
		t.Fatal("visit regressed")
	}
	pinned, err := s.Keep(clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.BeginTTLDisposal(func() time.Time { return s.Lifetime.CreatedAt.Add(48 * time.Hour) }); err == nil {
		t.Fatal("pinned disposal")
	}
	v := qualifyingVisit()
	v.Content = false
	if v.Qualifies() {
		t.Fatal("management response counted as content")
	}
	v = qualifyingVisit()
	v.SecPurpose = "PREFETCH, prerender"
	if v.Qualifies() {
		t.Fatal("speculative purpose list")
	}
	v = qualifyingVisit()
	v.UserAgent = "example-crawler"
	if v.Qualifies() {
		t.Fatal("known crawler")
	}
	v = qualifyingVisit()
	v.UserAgent = "A forged browser user-agent"
	if !v.Qualifies() {
		t.Fatal("classifier is not human authentication")
	}
}

func TestRecordRequiredFieldsAndNestedStrictness(t *testing.T) {
	p := planFixture(t, Create)
	raw, _ := json.Marshal(p)
	decode := func(raw []byte) error { _, err := DecodePlan(raw, p.Requester); return err }
	missingFields(t, raw, []string{"id", "action", "payload", "gateway_revision", "resource_class", "state_version", "policy_hash", "origin", "target_hash", "created_at", "expires_at", "incarnation", "name", "tree_digest"}, decode)
	corruptNested(t, raw, decode)
	raw, _ = json.Marshal(manifestFixture())
	decode = func(raw []byte) error { _, err := DecodeManifest(raw, 1); return err }
	missingFields(t, raw, []string{"schema_version", "generation", "zone", "entries"}, decode)
	corruptNested(t, raw, decode)
	raw, _ = json.Marshal(receiptFixture(t, Create))
	decode = func(raw []byte) error { _, err := DecodeReceipt(raw); return err }
	missingFields(t, raw, []string{"operation_id", "plan_id", "attempt_operation_id", "action", "manifest_generation", "incarnation", "name", "state", "visibility"}, decode)
}

func missingFields(t *testing.T, raw []byte, names []string, decode func([]byte) error) {
	t.Helper()
	for _, name := range names {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		delete(fields, name)
		bad, _ := json.Marshal(fields)
		if decode(bad) == nil {
			t.Fatalf("missing %s", name)
		}
	}
}

// objectMutations recursively perturbs one exact object at a time. This also
// reaches every nested entry, grant and lifetime rather than only root fields.
func objectMutations(raw []byte) [][]byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil && fields != nil {
		return mutateObject(raw, fields)
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	var result [][]byte
	for i, element := range list {
		result = append(result, mutateArray(list, i, element)...)
	}
	return result
}

func mutateObject(raw []byte, fields map[string]json.RawMessage) [][]byte {
	result := [][]byte{append([]byte(`{"unknown_nested":true,`), raw[1:]...)}
	if len(fields) == 0 {
		return [][]byte{[]byte(`{"unknown_nested":true}`)}
	}
	for key, value := range fields {
		result = append(result, mutateMember(raw, fields, key, value)...)
	}
	return result
}

func mutateMember(raw []byte, fields map[string]json.RawMessage, key string, value json.RawMessage) [][]byte {
	result := [][]byte{append([]byte(`{"`+key+`":`+string(value)+`,`), raw[1:]...)}
	nested := objectMutations(value)
	nested = append(nested, []byte(`null`))
	for _, bad := range nested {
		fields[key] = bad
		encoded, _ := json.Marshal(fields)
		result = append(result, encoded)
	}
	fields[key] = value
	return result
}

func mutateArray(list []json.RawMessage, index int, value json.RawMessage) [][]byte {
	var result [][]byte
	for _, bad := range objectMutations(value) {
		list[index] = bad
		encoded, _ := json.Marshal(list)
		result = append(result, encoded)
	}
	list[index] = value
	return result
}

func corruptNested(t *testing.T, raw []byte, decode func([]byte) error) {
	t.Helper()
	for _, bad := range objectMutations(raw) {
		if len(bad) == 0 || decode(bad) == nil {
			t.Fatalf("accepted nested mutation %s", bad)
		}
	}
}

func FuzzManifestDecode(f *testing.F) {
	raw, _ := json.Marshal(manifestFixture())
	f.Add(raw)
	for _, offset := range []string{"+24:00", "-24:00", "+02:00", "-02:30"} {
		addManifestTimeSeeds(f, raw, offset)
	}
	f.Add([]byte(`{"entries":null}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		m, err := DecodeManifest(raw, 200)
		if err != nil {
			return
		}
		canonical, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeManifest(canonical, 200); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAllPlanRequestsAndJSONDiscriminants(t *testing.T) {
	for _, action := range []Action{Create, Share, RevokeShare, Keep, Expire, Delete, Publish, TTLDispose, ReapUpload, GatewayEnable, GatewayDisable} {
		roundTripRequest(t, action)
	}
	for _, value := range []any{IncarnationID("d../forged"), GrantID("forged"), UploadID("../path"), OperationID("x/y")} {
		if _, err := json.Marshal(value); err == nil {
			t.Fatalf("forged identity %T", value)
		}
	}
	var op OperationID
	if err := json.Unmarshal([]byte(`"Op_1-a"`), &op); err != nil || op != "Op_1-a" {
		t.Fatal("operation ID decoder", err)
	}
	if err := json.Unmarshal([]byte(`null`), &op); err == nil {
		t.Fatal("null operation ID")
	}
}

func roundTripRequest(t *testing.T, action Action) {
	t.Helper()
	p := planFixture(t, action)
	request := PlanRequest{Action: action, Name: p.Name, Incarnation: p.Incarnation}
	switch action {
	case Create:
		request.Incarnation = ""
		request.UploadID = p.Payload.Create.UploadID
		request.TokenSHA256 = p.Payload.Create.TokenSHA256
	case Share:
		request.TokenSHA256 = p.Payload.Share.TokenSHA256
		request.GrantTTL = p.Payload.Share.GrantTTL
	case RevokeShare:
		request.GrantID = p.Payload.RevokeShare.GrantID
	case ReapUpload:
		request.UploadID = p.Payload.ReapUpload.UploadID
	case GatewayEnable, GatewayDisable:
		request.Gateway = p.Payload.Gateway
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(action, err)
	}
	var got PlanRequest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(action, err)
	}
	again, err := json.Marshal(got)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatal("request round trip", action, err)
	}
	corruptNested(t, raw, func(raw []byte) error { return json.Unmarshal(raw, &got) })
}

func TestPlanFingerprintBindsEachAuthoritativeInput(t *testing.T) {
	p := planFixture(t, Create)
	variations := []Plan{p, p, p, p, p, p, p, p, p}
	variations[0].Name = "different"
	variations[1].StateVersion++
	variations[2].GatewayRevision = "sha256:" + strings.Repeat("b", 64)
	variations[3].PolicyHash = "sha256:" + strings.Repeat("b", 64)
	variations[4].TargetHash = "sha256:" + strings.Repeat("b", 64)
	variations[5].Requester = "deploy:" + strings.Repeat("b", 64)
	variations[6].Origin = Browser
	variations[7].TreeDigest = "sha256:" + strings.Repeat("b", 64)
	variations[8].CreatedAt = p.CreatedAt.Add(time.Nanosecond)
	variations[8].ExpiresAt = p.ExpiresAt.Add(time.Nanosecond)
	for i, changed := range variations {
		other, err := NewPlan(changed)
		if err != nil || other.ID == p.ID {
			t.Fatalf("unbound field %d: %v", i, err)
		}
	}
	p.CreatedAt = p.CreatedAt.In(time.FixedZone("test", 3600))
	p.ExpiresAt = p.ExpiresAt.In(time.FixedZone("test", 3600))
	normalized, err := NewPlan(p)
	if err != nil || normalized.ID != p.ID {
		t.Fatal("time-zone alias changed identity", err)
	}
}

func TestTerminalStatesAndManifestOrdering(t *testing.T) {
	for _, state := range []State{Planned, Live, Suspended, Disposing, Disposed, Abandoned, State("unknown")} {
		if state.Terminal() != (state == Disposed || state == Abandoned) || state.Valid() != (state != "unknown") {
			t.Fatal("state classification", state)
		}
	}
	empty := Manifest{SchemaVersion: 1, Generation: 1, Zone: "example.test", Entries: []Entry{}}
	raw, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	var direct Manifest
	if err := json.Unmarshal(raw, &direct); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeManifest(raw, 0); err != nil {
		t.Fatal("empty generation", err)
	}
	m := manifestFixture()
	second := m.Entries[0]
	second.Name = "z"
	second.Incarnation = IncarnationID("d" + strings.Repeat("a", 25) + "e")
	second.OwnerGrants = []Grant{}
	m.Entries = append(m.Entries, second)
	if _, err := json.Marshal(m); err != nil {
		t.Fatal("ordered entries", err)
	}
	m.Entries[0], m.Entries[1] = m.Entries[1], m.Entries[0]
	if _, err := json.Marshal(m); err == nil {
		t.Fatal("unsorted entries")
	}
	r := receiptFixture(t, Create)
	raw, err = json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var directReceipt Receipt
	if err := json.Unmarshal(raw, &directReceipt); err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal([]byte(`{}`), &plan); err == nil {
		t.Fatal("plan JSON inferred trusted requester")
	}
}

func TestRecordByteBoundsExactly(t *testing.T) {
	p := planFixture(t, Create)
	plan, _ := json.Marshal(p)
	manifest, _ := json.Marshal(manifestFixture())
	receipt, _ := json.Marshal(receiptFixture(t, Create))
	checks := []struct {
		raw    []byte
		limit  int
		decode func([]byte) error
	}{
		{plan, MaxPlanBytes, func(raw []byte) error { _, err := DecodePlan(raw, p.Requester); return err }},
		{manifest, MaxManifestBytes, func(raw []byte) error { _, err := DecodeManifest(raw, 1); return err }},
		{receipt, MaxReceiptBytes, func(raw []byte) error { _, err := DecodeReceipt(raw); return err }},
	}
	for _, check := range checks {
		checkByteBound(t, check.raw, check.limit, check.decode)
	}
}

func checkByteBound(t *testing.T, raw []byte, limit int, decode func([]byte) error) {
	t.Helper()
	exact := append(bytes.Repeat([]byte(" "), limit-len(raw)), raw...)
	if err := decode(exact); err != nil {
		t.Fatalf("exact byte bound %d: %v", limit, err)
	}
	if decode(append([]byte(" "), exact...)) == nil {
		t.Fatalf("over byte bound %d", limit)
	}
}

func addManifestTimeSeeds(f *testing.F, raw []byte, offset string) {
	for _, field := range []string{"created_at", "window_start", "expires_at"} {
		value := "2026-11-06T10:00:00"
		if field == "expires_at" {
			value = "2026-11-06T10:01:00"
		}
		before := []byte(`"` + field + `":"` + value + `Z"`)
		after := []byte(`"` + field + `":"` + value + offset + `"`)
		f.Add(bytes.Replace(raw, before, after, 1))
	}
}
