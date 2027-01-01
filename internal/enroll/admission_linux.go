//go:build linux

package enroll

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/ShaulLavo/brine/internal/admission"
)

const admissionDir = "/var/lib/brine-admission"

type admissionNodeID struct{ Dev, Ino uint64 }

type admissionIdentity struct {
	Directory admissionNodeID `json:"directory"`
	Lock      admissionNodeID `json:"lock"`
}

func readAdmissionIdentity() (admissionIdentity, error) {
	if err := protectedParents(admissionDir + "/lock"); err != nil {
		return admissionIdentity{}, err
	}
	directory, err := admissionNode(admissionDir, true)
	if err != nil {
		return admissionIdentity{}, err
	}
	lock, err := admissionNode(admissionDir+"/lock", false)
	if err != nil {
		return admissionIdentity{}, err
	}
	return admissionIdentity{Directory: directory, Lock: lock}, nil
}

func admissionNode(path string, directory bool) (admissionNodeID, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return admissionNodeID{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return admissionNodeID{}, admission.ErrUnavailable
	}
	if directory && (!info.IsDir() || info.Mode().Perm() != 0755) ||
		!directory && (!info.Mode().IsRegular() || info.Mode().Perm() != 0644 || stat.Nlink != 1) {
		return admissionNodeID{}, admission.ErrUnavailable
	}
	return admissionNodeID{Dev: uint64(stat.Dev), Ino: stat.Ino}, nil
}

func (h *host) bindAdmission() error {
	identity, err := readAdmissionIdentity()
	if err != nil {
		return err
	}
	if h.r.Admission == nil || *h.r.Admission != identity {
		return admission.ErrInconsistent
	}
	return nil
}

// admissionRemovalStarted reports that an earlier undo, past the runner, began
// to delete admission. The state file goes first. Whatever is left must still
// be the recorded directory and lock.
func (h *host) admissionRemovalStarted() (bool, error) {
	if h.r.Admission == nil || h.r.Journal.Phase != Undoing || h.r.Journal.Intents["user"] {
		return false, nil
	}
	if _, err := os.Lstat(admissionDir + "/state.json"); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err := protectedParents(admissionDir); err != nil {
		return false, err
	}
	directory, err := admissionNode(admissionDir, true)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	lock, err := admissionNode(admissionDir+"/lock", false)
	lockRemoved := errors.Is(err, os.ErrNotExist)
	if err != nil && !lockRemoved {
		return false, err
	}
	if directory != h.r.Admission.Directory || !lockRemoved && lock != h.r.Admission.Lock {
		return false, admission.ErrInconsistent
	}
	return true, nil
}

func (h *host) requireFreshAdmission(ctx context.Context) error {
	if h.r.Admission == nil {
		if h.r.Journal.Phase != Enrolled {
			return nil
		}
		return admission.ErrInconsistent
	}
	if started, err := h.admissionRemovalStarted(); started || err != nil {
		return err
	}
	if err := h.bindAdmission(); err != nil {
		return err
	}
	directory, err := admission.OpenDirectory(admissionDir)
	if err != nil {
		return err
	}
	state, err := directory.Read(ctx)
	if err := errors.Join(err, directory.Close()); err != nil {
		return err
	}
	if !state.Open {
		return admission.ErrClosed
	}
	return nil
}

func (h *host) checkAdmissionInstall(ctx context.Context) (bool, error) {
	if h.r.Admission == nil {
		return false, nil
	}
	err := h.requireFreshAdmission(ctx)
	return err == nil, err
}

func (h *host) installAdmission(ctx context.Context) error {
	if h.r.Admission != nil {
		return h.requireFreshAdmission(ctx)
	}
	if err := h.dir(admissionDir, 0755, 0, 0); err != nil {
		return err
	}
	state, err := admission.Encode(admission.State{Version: 1, Open: true})
	if err != nil {
		return err
	}
	if err := h.file(admissionDir+"/lock", nil, 0644, false); err != nil {
		return err
	}
	if err := h.file(admissionDir+"/state.json", state, 0644, false); err != nil {
		return err
	}
	identity, err := readAdmissionIdentity()
	if err != nil {
		return err
	}
	h.r.Admission = &identity
	return h.Save(h.r.Journal)
}

func (h *host) acquireUndoAdmission(ctx context.Context) error {
	if h.r.Admission == nil || h.undoLease != nil {
		return nil
	}
	if started, err := h.admissionRemovalStarted(); started || err != nil {
		return err
	}
	acquire := h.acquireAdmission
	if acquire == nil {
		acquire = h.acquireProductionUndoAdmission
	}
	lease, err := acquire(ctx)
	if err != nil {
		return err
	}
	h.undoLease = lease
	return nil
}

func (h *host) acquireProductionUndoAdmission(ctx context.Context) (io.Closer, error) {
	if err := h.bindAdmission(); err != nil {
		return nil, err
	}
	directory, err := admission.OpenDirectory(admissionDir)
	if err != nil {
		return nil, err
	}
	lease, err := directory.AcquireExclusive(ctx)
	closeErr := directory.Close()
	if err != nil || closeErr != nil {
		if lease != nil {
			closeErr = errors.Join(closeErr, lease.Close())
		}
		return nil, errors.Join(err, closeErr)
	}
	return lease, nil
}

func (h *host) releaseUndoAdmission() error {
	if h.undoLease == nil {
		return nil
	}
	lease := h.undoLease
	h.undoLease = nil
	return lease.Close()
}

func (h *host) undoAdmission(context.Context) error {
	started, err := h.admissionRemovalStarted()
	if err == nil && !started && h.r.Admission != nil {
		err = h.bindAdmission()
	}
	if err != nil {
		return err
	}
	if err := h.releaseUndoAdmission(); err != nil {
		return err
	}
	for _, name := range []string{"state.json", "lock"} {
		if err := h.restoreFile(admissionDir + "/" + name); err != nil {
			return err
		}
	}
	if err := os.Remove(admissionDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	h.r.Admission = nil
	return h.Save(h.r.Journal)
}
