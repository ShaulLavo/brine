package dispatch

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

func TestDropRequestBoundsAndStrictChunks(t *testing.T) {
	if RequestLimit != 2<<20 || DropChunkLimit != 1<<20 {
		t.Fatal("transport limits changed")
	}
	a := DropChunkArgs{OperationID: "upload-one", Offset: 0, Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), DropChunkLimit)), Digest: "sha256:" + strings.Repeat("a", 64)}
	raw, _ := json.Marshal(a)
	encoded, err := EncodeRequest(Request{SchemaVersion: SchemaVersion, Op: "drop_upload_chunk", RequestID: "one", Args: raw})
	if err != nil || len(encoded) > RequestLimit-500000 {
		t.Fatal(len(encoded), err)
	}
	bad := []string{strings.Replace(string(raw), `"offset":0`, `"offset":-1`, 1), strings.Replace(string(raw), `"operation_id":"upload-one"`, `"operation_id":"../bad"`, 1), strings.TrimSuffix(string(raw), "}") + `,"unknown":true}`}
	for _, input := range bad {
		if _, err := decodeDropChunk([]byte(input)); err == nil {
			t.Fatal("accepted invalid chunk")
		}
	}
	for _, value := range []string{"eB==", "eA==\n", " eA==", "eA", base64.StdEncoding.EncodeToString(make([]byte, DropChunkLimit+1))} {
		if _, err := DecodeDropChunkBytes(value); err == nil {
			t.Fatal("accepted invalid base64 or size")
		}
	}
}
func TestDropPlanClosedUnionAndAuthorization(t *testing.T) {
	raw := json.RawMessage(`{"action":"keep","name":"demo","incarnation":"daaaaaaaaaaaaaaaaaaaaaaaaaa","token_sha256":"sha256:` + strings.Repeat("a", 64) + `"}`)
	if _, err := decodeDropPlan(raw); err == nil {
		t.Fatal("cross-action input accepted")
	}
	raw = json.RawMessage(`{"plan_id":"sha256:` + strings.Repeat("a", 64) + `","idempotency_key":"one"}`)
	request, _ := json.Marshal(Request{SchemaVersion: SchemaVersion, Op: "drop_apply", RequestID: "one", Args: raw})
	_, err := NewServer("test", nil).Handle(t.Context(), bytes.NewReader(request))
	if err == nil || result.Classify(err).Code() != result.DispatchOperationRefused {
		t.Fatal(err)
	}
	if OperationTimeout("drop_plan") != PlanWorkTimeout {
		t.Fatal("missing plan budget")
	}
}
func TestDropResponseCrossedAndNullFields(t *testing.T) {
	for _, data := range []string{`{"plan_id":null,"zone":"drop.example"}`, `{"plan_id":"sha256:` + strings.Repeat("a", 64) + `","zone":"DROP.example"}`, `{"plan_id":"sha256:` + strings.Repeat("a", 64) + `","zone":"drop.example","token":"secret"}`} {
		if _, err := decodeDropPlanResult([]byte(data)); err == nil {
			t.Fatal("invalid response accepted")
		}
	}
}
