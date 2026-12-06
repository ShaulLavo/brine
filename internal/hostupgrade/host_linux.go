//go:build linux

package hostupgrade

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

// Fixed production locations. The forced command runs Binary, so the
// installed path never changes.
const (
	Binary         = "/usr/local/bin/brine"
	Dir            = "/var/lib/brine"
	stateDir       = "/home/brine/.local/state/brine"
	admissionDir   = "/var/lib/brine-admission"
	enrollmentLock = "/var/lib/brine-enrollment/lock"
	runuser        = "/usr/sbin/runuser"
	runnerName     = "brine"
	drainPoll      = 200 * time.Millisecond
)

// ProductionPaths are the enrolled host's locations.
func ProductionPaths() Paths { return Paths{Binary: Binary, Dir: Dir, StateDir: stateDir} }

// SystemHost drives a real enrolled host as root.
type SystemHost struct{ Exec localexec.InputRunner }

func (h SystemHost) runner() localexec.InputRunner {
	if h.Exec == nil {
		return localexec.ExecRunner{}
	}
	return h.Exec
}

func (SystemHost) LockEnrollment(context.Context) (io.Closer, error) {
	// #nosec G304 -- Fixed root-owned enrollment lock; enrollment created it.
	f, err := os.OpenFile(enrollmentLock, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return nil, errors.Join(errors.New("unprotected enrollment lock"), f.Close())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(errors.New("enrollment or another upgrade is running"), f.Close())
	}
	return f, nil
}

func withAdmission[T any](fn func(*admission.Directory) (T, error)) (T, error) {
	directory, err := admission.OpenDirectory(admissionDir)
	if err != nil {
		var zero T
		return zero, err
	}
	value, err := fn(directory)
	return value, errors.Join(err, directory.Close())
}

func (SystemHost) AdmissionOpen(ctx context.Context) (bool, error) {
	return withAdmission(func(d *admission.Directory) (bool, error) {
		state, err := d.Read(ctx)
		if err != nil {
			return false, err
		}
		return state.Open, nil
	})
}

func (SystemHost) SetAdmission(ctx context.Context, open bool) error {
	_, err := withAdmission(func(d *admission.Directory) (struct{}, error) {
		return struct{}{}, d.SetOpen(ctx, open)
	})
	return err
}

// Drain polls the non-blocking exclusive flock until every shared lease is
// released or ctx ends.
func (SystemHost) Drain(ctx context.Context) (Lease, error) {
	return withAdmission(func(d *admission.Directory) (Lease, error) {
		ticker := time.NewTicker(drainPoll)
		defer ticker.Stop()
		for {
			lease, err := d.AcquireExclusive(ctx)
			if err == nil {
				return lease, nil
			}
			if !errors.Is(err, admission.ErrClosed) {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
			}
		}
	})
}

// DrainReplaced stops any runner-owned host process still executing a replaced
// binary at binaryPath before admission reopens.
func (h SystemHost) DrainReplaced(ctx context.Context, binaryPath string) error {
	uid, _, err := h.Runner()
	if err != nil {
		return err
	}
	return drainReplacedProcesses(ctx, "/proc", binaryPath, uid, true)
}

func (h SystemHost) asRunner(ctx context.Context, stdin []byte, args ...string) (localexec.Output, error) {
	return h.runner().RunInput(ctx, runnerCommand(stdin, args...))
}

func runnerCommand(stdin []byte, args ...string) localexec.Command {
	return localexec.Command{Path: runuser, Args: append([]string{"-u", runnerName, "--"}, args...), Stdin: stdin, Dir: "/", OutputLimit: dispatch.ResponseLimit}
}

// StageStore runs the staged binary's hidden upgrade-store command as the
// runner with the locked lease as its descriptor 3, and maps its refusal back
// to *store.UnfinishedError.
func (h SystemHost) StageStore(ctx context.Context, binary string, lease *os.File) error {
	command := runnerCommand(nil, binary, "host", "upgrade-store", "--json")
	command.ExtraFiles = []*os.File{lease}
	out, err := h.runner().RunInput(ctx, command)
	if err == nil {
		return nil
	}
	if operations, ok := unfinishedOperations(out.Stdout); ok {
		return &store.UnfinishedError{Operations: operations}
	}
	return errors.Join(err, errors.New(string(boundedTail(out.Stderr))))
}

func unfinishedOperations(raw []byte) ([]string, bool) {
	var envelope struct {
		Error *struct {
			Code    result.Code `json:"code"`
			Details *struct {
				Operations []string `json:"operations"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error == nil || envelope.Error.Code != result.UpgradeRefused || envelope.Error.Details == nil || len(envelope.Error.Details.Operations) == 0 {
		return nil, false
	}
	return envelope.Error.Details.Operations, true
}

func boundedTail(raw []byte) []byte {
	if len(raw) > 2048 {
		return raw[len(raw)-2048:]
	}
	return raw
}

func (h SystemHost) CheckStore(ctx context.Context) error {
	out, err := h.asRunner(ctx, nil, Binary, "host", "init-store", "--check")
	if err != nil {
		return errors.Join(err, errors.New(string(boundedTail(out.Stderr))))
	}
	return nil
}

// serve sends one request through the forced command's exact entry point.
// source binds every request but ping to the build it expects to reach.
func (h SystemHost) serve(ctx context.Context, op, source string, args json.RawMessage) (result.Envelope, error) {
	request, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: op, RequestID: "host-upgrade", Args: args, Source: source})
	if err != nil {
		return result.Envelope{}, err
	}
	out, err := h.asRunner(ctx, request, "/usr/bin/env", "BRINE_AUTHENTICATED=deploy", Binary, "host", "serve")
	envelope, decodeErr := dispatch.DecodeResponse(out.Stdout, op)
	if decodeErr != nil {
		return result.Envelope{}, errors.Join(decodeErr, err)
	}
	if !envelope.OK {
		return envelope, result.New(envelope.Error.Code, err)
	}
	return envelope, nil
}

func (h SystemHost) Ping(ctx context.Context) (dispatch.PingData, error) {
	envelope, err := h.serve(ctx, "ping", "", json.RawMessage(`{}`))
	if err != nil {
		return dispatch.PingData{}, err
	}
	ping, ok := envelope.Data.(dispatch.PingData)
	if !ok {
		return dispatch.PingData{}, errors.New("ping response has no data")
	}
	return ping, nil
}

// FollowUp reads the store through the runtime factory with a reconcile
// preview, which ping bypasses, bound to the upgraded source.
func (h SystemHost) FollowUp(ctx context.Context, source string) error {
	_, err := h.serve(ctx, "reconcile", source, json.RawMessage(`{"dry_run":true}`))
	return err
}

func (SystemHost) Runner() (int, int, error) {
	identity, err := user.Lookup(runnerName)
	if err != nil {
		return 0, 0, err
	}
	if identity.HomeDir != "/home/brine" {
		return 0, 0, errors.New("unexpected runner home")
	}
	uid, err := strconv.Atoi(identity.Uid)
	if err != nil || uid == 0 {
		return 0, 0, errors.Join(errors.New("invalid runner uid"), err)
	}
	gid, err := strconv.Atoi(identity.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func (SystemHost) Owner() (int, int) { return 0, 0 }
