package dispatch

import (
	"context"
	"strings"
	"testing"
)

func TestRestoreRequestIsStrictMetadataSubmission(t *testing.T) {
	class, ok := ClassOf("restore_test")
	if !ok || class != Mutating {
		t.Fatal("restore test submission must be mutating metadata write")
	}
	capability, ok := ResolveCapability(context.Background(), "restore_test")
	if !ok || capability != CapabilityMetadataSubmit || !capability.RequiresAuthorization() {
		t.Fatalf("unexpected restore_test capability: %q ok=%t", capability, ok)
	}
	valid := `{"app":"hello","database":"main","txid":"7","point":""}`
	if _, err := decodeRestoreTest([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		strings.Replace(valid, `"point":""`, `"point":"p1"`, 1),
		strings.Replace(valid, `"txid":"7"`, `"txid":"0"`, 1),
		strings.Replace(valid, `"txid":"7"`, `"txid":"+7"`, 1),
		strings.Replace(valid, `"txid":"7"`, `"txid":null`, 1),
		strings.Replace(valid, `"database":"main"`, `"database":"main","database":"audit"`, 1),
		strings.Replace(valid, `"point":""`, `"point":"","sql":"SELECT 1"`, 1),
		strings.Replace(valid, `"database":"main",`, ``, 1),
	} {
		if _, err := decodeRestoreTest([]byte(raw)); err == nil {
			t.Fatal("unsafe restore request accepted", raw)
		}
	}
}
