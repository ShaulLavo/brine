//go:build linux

package dropops

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func (e *Executor) reap(ctx context.Context, op ops.Operation, p drop.Plan, a store.DropAttempt, c Configuration) error {
	upload := string(p.Payload.ReapUpload.UploadID)
	// The stable input lease excludes an append/preparation consumer through the
	// entire reap, while store admission excludes already-claimed preparations.
	input, err := lease(ctx, e.StateDir, upload, "input", true)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	u, err := e.Store.ReadDropUpload(ctx, upload)
	if err != nil {
		return err
	}
	if u.State == "reaped" {
		return e.Files.checkAbsent("uploads/"+upload, "trash/"+upload)
	}
	if err = e.Store.BeginDropReap(ctx, op.ID); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "trash", "intent"); err != nil {
		return err
	}
	files, err := e.uploadFiles(ctx, upload)
	if err != nil {
		return err
	}
	raw, err := e.Store.ReadDropUploadEvidence(ctx, upload, true)
	if err == nil {
		var seal Seal
		if err = json.Unmarshal(raw, &seal); err != nil {
			return err
		}
		if err = e.Files.reapSeal(ctx, upload, seal); err != nil {
			return err
		}
	} else if errors.Is(err, store.ErrNotFound) {
		if err = e.Files.cleanWorkspace(ctx, "uploads/"+upload+"/tree", files.Tree, c.Limits.Files); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = unix.Unlinkat(int(e.Files.file.Fd()), "uploads/"+upload+"/tree", unix.AT_REMOVEDIR); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		return err
	}
	if err = e.Files.removeInput(upload, files); err != nil {
		return err
	}
	if err = unix.Syncfs(int(e.Files.file.Fd())); err != nil {
		return err
	}
	f, err := e.Files.open("uploads/"+upload, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if f != nil {
		_ = f.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		return refuse()
	}
	absent, _ := json.Marshal(struct {
		UploadID string      `json:"upload_id"`
		Identity UploadFiles `json:"identity"`
	}{upload, files})
	if err = e.Store.RecordDropEffect(ctx, op.ID, "absence", absent); err != nil {
		return err
	}
	if err = e.step(ctx, op, p, a, "absence", "settled"); err != nil {
		return err
	}
	return e.Store.CompleteDropReap(ctx, op.ID)
}
func (f *Filesystem) reapSeal(ctx context.Context, upload string, s Seal) error {
	source, target := "uploads/"+upload+"/tree", "trash/"+upload
	actual, err := f.census(ctx, source, len(s.Members))
	if err == nil {
		if !sameSealedMembers(actual, s.Members) {
			return refuse()
		}
		held, err := f.open(source, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		err = errors.Join(held.Chmod(0700), held.Close())
		if err != nil {
			return err
		}
		if err = unix.Renameat2(int(f.file.Fd()), source, int(f.file.Fd()), target, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return f.removeSealed(ctx, target, s)
}
