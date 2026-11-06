//go:build linux

package dropops

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
)

const ChunkLimit = 1 << 20

// Chunk validates task authority, worker liveness and the exact input lease.
// It never resumes an unreconciled dead detached task.
func (e *Executor) Chunk(ctx context.Context, id, requester string, offset int64, data []byte, digest string) (int64, error) {
	if len(data) == 0 || len(data) > ChunkLimit || hash(data) != digest {
		return 0, refuse()
	}
	c, err := e.configuration(ctx, requester)
	if err != nil {
		return 0, err
	}
	op, err := e.Store.GetOperation(ctx, id)
	if err != nil {
		return 0, err
	}
	if op.Kind != ops.DropUploadPrepare && op.Kind != ops.DropResolve || op.State != ops.Preflight || op.Requester != requester {
		return 0, refuse()
	}
	in, err := e.Store.LoadDropUploadInput(ctx, op.SecretRef)
	if err != nil {
		return 0, err
	}
	if in.PolicyHash != c.Admission.PolicyHash || in.TargetHash != c.Admission.TargetHash || in.GatewayRevision != c.Admission.GatewayRevision {
		return 0, refuse()
	}
	attempt, err := e.Store.ReadDropAttempt(ctx, id)
	if err != nil || !attempt.IsUpload {
		return 0, refuse()
	}
	upload := attempt.AttemptOperationID
	if err = workerAlive(ctx, e.StateDir, upload); err != nil {
		return 0, err
	}
	lock, err := lease(ctx, e.StateDir, upload, "input", true)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	if err = workerAlive(ctx, e.StateDir, upload); err != nil {
		return 0, err
	}
	entry, err := e.Store.BeginDropChunk(ctx, id, requester, store.DropChunk{Offset: offset, Length: int64(len(data)), Digest: digest})
	if err != nil {
		return 0, err
	}
	files, err := e.uploadFiles(ctx, upload)
	if err != nil {
		return 0, err
	}
	archive, err := e.Files.archive(upload, files)
	if err != nil {
		return 0, err
	}
	defer func() { _ = archive.Close() }()
	u, err := e.Store.ReadDropUpload(ctx, upload)
	if err != nil {
		return 0, err
	}
	if err = reconcileAppend(ctx, archive, u.CommittedLength, entry, data); err != nil {
		return 0, err
	}
	if err = e.Store.CommitDropChunk(ctx, id, entry); err != nil {
		return 0, err
	}
	return entry.Offset + entry.Length, nil
}
func reconcileAppend(ctx context.Context, file *os.File, committed int64, c store.DropChunk, data []byte) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	end := c.Offset + c.Length
	if info.Size() < committed {
		return refuse()
	}
	if c.Committed {
		if end > committed {
			return refuse()
		}
		return verifyRange(ctx, file, c)
	}
	if info.Size() > max(committed, end) {
		return refuse()
	}
	if committed != c.Offset {
		return refuse()
	}
	if info.Size() == end && verifyRange(ctx, file, c) == nil {
		return file.Sync()
	}
	// A partial or changed recorded tail is not committed authority. Truncate only
	// this owned, single-link archive to its durable ledger length before retry.
	if err = file.Truncate(committed); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	n, err := file.WriteAt(data, committed)
	if err != nil || n != len(data) {
		return errors.Join(err, io.ErrShortWrite)
	}
	return file.Sync()
}
func verifyRange(ctx context.Context, file *os.File, c store.DropChunk) error {
	raw := make([]byte, c.Length)
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := file.ReadAt(raw, c.Offset)
	if err != nil || int64(n) != c.Length || hash(raw) != c.Digest {
		return refuse()
	}
	return nil
}
