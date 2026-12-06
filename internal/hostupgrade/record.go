// Package hostupgrade moves an enrolled host's Brine binary and control store
// forward together, as root, under the admission fence. A durable record lets
// a rerun after an error, a kill or a reboot finish or roll back.
package hostupgrade

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/ShaulLavo/brine/internal/strictjson"
)

// State is the durable upgrade state. Before Publishing nothing live has
// changed; Publishing may have replaced either file; Committed and RolledBack
// never touch the files again.
type State string

const (
	Publishing State = "publishing"
	Committed  State = "committed"
	RolledBack State = "rolled_back"
)

// Step names where an upgrade stopped. They are fixed strings that reach the
// client in error details.
const (
	StepFence    = "fence"
	StepStage    = "stage"
	StepBackup   = "backup"
	StepPublish  = "publish"
	StepVerify   = "verify"
	StepRollback = "rollback"
	StepReopen   = "reopen"
	StepFollowUp = "follow_up"
	// StepInterrupted marks a rollback that a rerun started after finding
	// an unfinished publish.
	StepInterrupted = "interrupted"
	// StepRelease is the client's download and check of its own release
	// host binary. The host never reports it.
	StepRelease = "release"
)

const maxRecordBytes = 4 << 10

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Record is upgrade.json. Build and PreviousBuild are executable SHA-256s;
// PreviousStore is the SHA-256 of control.db.prev. Step is set once a
// rollback starts.
type Record struct {
	Version       int    `json:"version"`
	State         State  `json:"state"`
	Source        string `json:"source"`
	Build         string `json:"build"`
	PreviousBuild string `json:"previous_build"`
	PreviousStore string `json:"previous_store"`
	Step          string `json:"step"`
}

var errInvalidRecord = errors.New("invalid upgrade record")

func decodeRecord(raw []byte) (Record, error) {
	if len(raw) > maxRecordBytes {
		return Record{}, errInvalidRecord
	}
	fields, err := strictjson.Object(raw, "version", "state", "source", "build", "previous_build", "previous_store", "step")
	if err != nil {
		return Record{}, errors.Join(errInvalidRecord, err)
	}
	var r Record
	var errs []error
	r.Version, err = strictjson.Value[int](fields["version"])
	errs = append(errs, err)
	r.State, err = strictjson.Value[State](fields["state"])
	errs = append(errs, err)
	for name, target := range map[string]*string{"source": &r.Source, "build": &r.Build, "previous_build": &r.PreviousBuild, "previous_store": &r.PreviousStore, "step": &r.Step} {
		*target, err = strictjson.Value[string](fields[name])
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return Record{}, errors.Join(errInvalidRecord, err)
	}
	if !r.valid() {
		return Record{}, errInvalidRecord
	}
	return r, nil
}

func (r Record) valid() bool {
	if r.Version != 1 || r.Source == "" || !hashPattern.MatchString(r.Build) || !hashPattern.MatchString(r.PreviousBuild) || !hashPattern.MatchString(r.PreviousStore) {
		return false
	}
	switch r.State {
	case Publishing, Committed:
		return true
	case RolledBack:
		return r.Step != ""
	}
	return false
}

func readRecord(path string) (Record, bool, error) {
	raw, err := readPrivate(path, maxRecordBytes)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	r, err := decodeRecord(raw)
	return r, err == nil, err
}

// replaceRecord renames a synced temporary file over upgrade.json. The
// caller syncs the directory before relying on the new record.
func replaceRecord(path string, r Record) error {
	if !r.valid() {
		return errInvalidRecord
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	staged := filepath.Join(filepath.Dir(path), ".upgrade.json.new")
	if err := writeFileSynced(staged, raw, 0600); err != nil {
		return err
	}
	return os.Rename(staged, path)
}
