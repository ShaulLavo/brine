// Package admission reads the protected marker that controls Brine host work.
package admission

import (
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

const MaxStateBytes = 16 << 10

var (
	ErrUnavailable  = errors.New("admission_unavailable")
	ErrClosed       = errors.New("admission_closed")
	ErrInconsistent = errors.New("admission_inconsistent")
	ErrNotHeld      = errors.New("admission_lease_not_held")
)

type State struct {
	Version int  `json:"version"`
	Open    bool `json:"open"`
}

func Decode(raw []byte) (State, error) {
	if len(raw) > MaxStateBytes {
		return State{}, ErrUnavailable
	}
	fields, err := strictjson.Object(raw, "version", "open")
	if err != nil {
		return State{}, errors.Join(ErrUnavailable, err)
	}
	version, err := strictjson.Value[int](fields["version"])
	if err != nil || version != 1 {
		return State{}, ErrUnavailable
	}
	open, err := strictjson.Value[bool](fields["open"])
	if err != nil {
		return State{}, errors.Join(ErrUnavailable, err)
	}
	return State{Version: version, Open: open}, nil
}

func Encode(state State) ([]byte, error) {
	if state.Version != 1 {
		return nil, ErrUnavailable
	}
	return json.Marshal(state)
}
