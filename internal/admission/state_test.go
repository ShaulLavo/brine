package admission

import (
	"errors"
	"strings"
	"testing"
)

func TestStateCodec(t *testing.T) {
	for _, open := range []bool{true, false} {
		expected := State{Version: 1, Open: open}
		raw, err := Encode(expected)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := Decode(raw)
		if err != nil || actual != expected {
			t.Fatalf("state = %+v, want %+v: %v", actual, expected, err)
		}
	}
}

func TestCodecRefusesMalformedState(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"version":2,"open":true}`, `{"version":1,"open":null}`,
		`{"version":1,"Open":true}`, `{"version":1,"open":false,"open":true}`,
		`{"version":1,"open":false,"pending":{}}`, `{"version":1,"open":false}{}`,
		strings.Repeat("x", MaxStateBytes+1),
	} {
		if _, err := Decode([]byte(raw)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("malformed marker returned %v", err)
		}
	}
}
