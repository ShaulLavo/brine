package host

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
)

const sqliteChangeHelperArg = localexec.SQLiteChangeHelperArgument
const sqliteChangeHelperInputLimit = localexec.SQLiteChangeHelperInputLimit

// SQLiteChangeHelperRequested is a closed argv match, not a dispatcher operation.
func SQLiteChangeHelperRequested(args []string) bool {
	return len(args) == 1 && args[0] == sqliteChangeHelperArg
}

type sqliteChangeHelperInput struct {
	Filename   string                  `json:"filename"`
	Limits     sqliteChangeLimits      `json:"limits"`
	Migration  data.AdditiveMigration  `json:"migration"`
	Invariants []data.RestoreInvariant `json:"invariants"`
}

type sqliteChangeHelperResult struct {
	ChildStarted bool                         `json:"-"`
	ChildDrained bool                         `json:"-"`
	Code         string                       `json:"code"`
	Schema       data.SQLiteSchemaObservation `json:"schema"`
}

// RunSQLiteChangeHelper uses only fixed inherited descriptors. It does not open
// runtime state, submit work, acquire locks or interpret environment authority.
func RunSQLiteChangeHelper(ctx context.Context, input io.Reader, output io.Writer) int {
	raw, err := io.ReadAll(io.LimitReader(input, sqliteChangeHelperInputLimit+1))
	var in sqliteChangeHelperInput
	if err != nil || len(raw) > sqliteChangeHelperInputLimit || sqliteChangeDecodeHelper(raw, &in) != nil {
		return 2
	}
	result := sqliteChangeHelperResult{}
	result.Schema, err = runSQLiteChangeHelper(ctx, in)
	if err != nil {
		result.Code = "staging_limit_unavailable"
	}
	if err == nil {
		result.Code = "staged"
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 2
	}
	if err != nil {
		return 1
	}
	return 0
}

func sqliteChangeDecodeHelper(raw []byte, in *sqliteChangeHelperInput) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(in)
}
