//go:build linux

package enroll

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/store"
)

func (h *host) inspectControlStore(ctx context.Context) (*store.BootstrapProof, error) {
	out, err := h.run(ctx, false, "runuser", "-u", "brine", "--", binaryPath, "host", "init-store", "--inspect")
	if err != nil {
		return nil, err
	}
	var proof *store.BootstrapProof
	if len(out.Stdout) > 4096 || json.Unmarshal([]byte(out.Stdout), &proof) != nil {
		return nil, errors.New("invalid control store enrollment proof")
	}
	return proof, nil
}

func (h *host) checkControlStore(ctx context.Context) (bool, error) {
	proof, err := h.inspectControlStore(ctx)
	if err != nil {
		return false, err
	}
	if proof == nil {
		return false, nil
	}
	if proof.Partial {
		if !h.r.Journal.Intents["control-store"] {
			return false, errors.New("preexisting partial control store without enrollment intent")
		}
		return false, nil
	}
	if h.r.ControlStore != nil {
		return true, nil
	}
	if proof.Generation != 0 || proof.Revision != 0 {
		return false, errors.New("preexisting control store has durable activity")
	}
	if !h.r.Journal.Intents["control-store"] {
		return false, errors.New("preexisting control store without enrollment intent")
	}
	return false, nil
}

func (h *host) initializeControlStore(ctx context.Context) error {
	before, err := h.inspectControlStore(ctx)
	if err != nil {
		return err
	}
	if before != nil && !before.Partial && (before.Generation != 0 || before.Revision != 0) {
		return errors.New("preexisting control store has durable activity")
	}
	if before == nil || before.Partial {
		if _, err := h.run(ctx, true, "runuser", "-u", "brine", "--", binaryPath, "host", "init-store"); err != nil {
			return err
		}
	}
	proof, err := h.inspectControlStore(ctx)
	if err != nil || proof == nil || proof.Partial || proof.Generation != 0 || proof.Revision != 0 {
		return errors.Join(errors.New("control store bootstrap proof unavailable"), err)
	}
	h.r.ControlStore = proof
	return h.Save(h.r.Journal)
}

func (h *host) undoControlStore(ctx context.Context) error {
	if h.r.ControlStore == nil {
		return nil
	}
	if h.undoLease == nil && h.r.Admission != nil {
		if err := h.acquireUndoAdmission(ctx); err != nil {
			return err
		}
		defer func() { _ = h.releaseUndoAdmission() }()
	}
	proof, err := store.EncodeBootstrapProof(*h.r.ControlStore)
	if err != nil {
		return err
	}
	_, err = h.run(ctx, true, "runuser", "-u", "brine", "--", binaryPath, "host", "init-store", "--undo-proof", string(proof))
	if err != nil {
		return err
	}
	h.r.ControlStore = nil
	return h.Save(h.r.Journal)
}
