package target

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func TestSQLiteStorageOptionalLegacyJSONUnchanged(t *testing.T) {
	raw := fixture(t, "ready-arm64")
	snapshot, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := Encode(snapshot)
	if err != nil || !bytes.Equal(raw, encoded) || bytes.Contains(encoded, []byte(`"storage"`)) {
		t.Fatal("optional evidence changed legacy JSON", err)
	}
}

func TestSQLiteStorageMalformedPresentEvidenceRefuses(t *testing.T) {
	snapshot, err := Decode(fixture(t, "ready-arm64"))
	if err != nil {
		t.Fatal(err)
	}
	facts := Known([]PersistentDatabase{{Storage: &data.SQLiteStorageView{}}})
	snapshot.PersistentData = &facts
	if _, err = Encode(snapshot); err == nil {
		t.Fatal("present malformed storage erased or ignored")
	}
}
