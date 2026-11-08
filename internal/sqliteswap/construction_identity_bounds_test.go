package sqliteswap

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func TestConstructionIdentityConservativeCeiling(t *testing.T) {
	f := constructionIdentityFixture(data.SQLiteFileIdentityXFSLE, 129)
	if f.Validate() != nil {
		t.Fatal("field-domain fixture invalid")
	}
	constructionIdentityMaxNumbers(reflect.ValueOf(&f).Elem())
	// This width-only combination has invalid roles, modes, handle types, sizes
	// and sequence. It bounds bytes; it is deliberately NOT an accepted record.
	if !errors.Is(f.Validate(), ErrRecord) {
		t.Fatal("type-width fixture mistaken for accepted comparison data")
	}
	ceiling := constructionIdentityJSON(t, f)
	if len(ceiling) != 10800 || len(ceiling) >= ConstructionIdentityLimit {
		t.Fatalf("type-width ceiling %d, want 10800 below %d", len(ceiling), ConstructionIdentityLimit)
	}
	constructionIdentityRejectBytes(t, ceiling, ErrRecord)
	t.Logf("complete conservative type-width ceiling=%d; accepted synthetic XFS-129 fixture=10261; cap=%d", len(ceiling), ConstructionIdentityLimit)
}

// Operates only on this test-owned bounded value. Never used for production
// normalization, handle interpretation, or a representation acceptance rule.
func constructionIdentityMaxNumbers(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		constructionIdentityMaxStruct(v)
	case reflect.Array, reflect.Slice:
		constructionIdentityMaxElements(v)
	case reflect.Pointer:
		if !v.IsNil() {
			constructionIdentityMaxNumbers(v.Elem())
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(^uint64(0) >> (64 - v.Type().Bits()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(-1 << (v.Type().Bits() - 1))
	}
}

func constructionIdentityMaxStruct(v reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		constructionIdentityMaxNumbers(v.Field(i))
	}
}

func constructionIdentityMaxElements(v reflect.Value) {
	for i := 0; i < v.Len(); i++ {
		constructionIdentityMaxNumbers(v.Index(i))
	}
}
