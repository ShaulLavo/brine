//go:build linux

// Package dropops connects bounded drop files to the existing durable jobs engine.
package dropops

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/dropartifact"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

// Gateway is the joined U8/U9 configuration, live process and drain boundary.
// Store heads or matching hashes alone cannot implement these methods.
type Gateway interface {
	Drain(context.Context, ops.Operation, drop.Plan) (DrainReceipt, error)
	Confirm(context.Context, string) error
	Publish(context.Context, ops.Operation, drop.Plan) (store.DropGatewayHead, error)
}
type DrainReceipt struct {
	OperationID        string             `json:"operation_id"`
	AttemptOperationID string             `json:"attempt_operation_id"`
	Incarnation        drop.IncarnationID `json:"incarnation"`
	Generation         uint64             `json:"generation"`
	Digest             string             `json:"digest"`
	BootID             string             `json:"boot_id"`
}

type Configuration struct {
	Admission                   store.DropAdmission
	Namespace                   drop.Namespace
	Limits                      dropartifact.Limits
	TTL                         time.Duration
	ReserveBytes, ReserveInodes int64
	ShareTTLMax                 time.Duration
}
type Executor struct {
	ObserveCapacity func(context.Context, Configuration) (store.DropCapacity, error)
	Store           *store.Store
	Jobs            jobs.Service
	Files           *Filesystem
	StateDir        string
	Config          func(context.Context) (Configuration, error)
	Gateway         Gateway
	Clock           drop.Clock
	IdleTimeout     time.Duration
}

func (e *Executor) now() time.Time {
	if e.Clock != nil {
		return e.Clock().UTC()
	}
	return time.Now().UTC()
}
func (e *Executor) configuration(ctx context.Context, requester string) (Configuration, error) {
	if e.Store == nil || e.Files == nil || e.Config == nil {
		return Configuration{}, result.New(result.DependencyMissing, nil)
	}
	c, err := e.Config(ctx)
	if err != nil {
		return c, err
	}
	if c.Admission.Requester != requester {
		return c, result.New(result.PolicyRefused, nil)
	}
	c.Admission.Now = e.now()
	return c, nil
}
func (e *Executor) confirm(ctx context.Context, revision string) error {
	if e.Gateway == nil {
		return result.New(result.DependencyMissing, nil)
	}
	return e.Gateway.Confirm(ctx, revision)
}
func (e *Executor) UploadPlan(ctx context.Context, in store.DropUploadInput) (string, error) {
	c, err := e.configuration(ctx, e.Jobs.Requester)
	if err != nil {
		return "", err
	}
	if err = e.confirm(ctx, c.Admission.GatewayRevision); err != nil {
		return "", err
	}
	in.Requester, in.TargetHash, in.PolicyHash, in.GatewayRevision = c.Admission.Requester, c.Admission.TargetHash, c.Admission.PolicyHash, c.Admission.GatewayRevision
	in.Zone = c.Namespace.Zone()
	in.CreatedAt, in.ExpiresAt = c.Admission.Now, c.Admission.Now.Add(drop.PlanTTL)
	if in.InputBytes > c.Limits.InputBytes {
		return "", refuse()
	}
	return e.Store.SaveDropUploadInput(ctx, in, c.Admission.Limits)
}
func (e *Executor) UploadApply(ctx context.Context, plan, key string) (jobs.Accepted, error) {
	in, err := e.Store.LoadDropUploadInput(ctx, plan)
	if err != nil {
		return jobs.Accepted{}, err
	}
	if in.Requester != e.Jobs.Requester {
		return jobs.Accepted{}, refuse()
	}
	return e.Jobs.Submit(ctx, ops.Intent{Kind: ops.DropUploadPrepare, SecretRef: plan}, key)
}
func (e *Executor) Prepare(ctx context.Context, op ops.Operation) (json.RawMessage, error) {
	if op.Kind != ops.DropUploadPrepare && op.Kind != ops.DropResolve || op.State != ops.Preflight {
		return nil, refuse()
	}
	attempt, err := e.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil || !attempt.IsUpload {
		return nil, refuse()
	}
	upload := attempt.AttemptOperationID
	lifetime, err := lease(ctx, e.StateDir, upload, "worker", false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lifetime.Close() }()
	c, err := e.configuration(ctx, op.Requester)
	if err != nil {
		return nil, err
	}
	in, err := e.Store.LoadDropUploadInput(ctx, op.SecretRef)
	if err != nil {
		return nil, err
	}
	if err = e.confirm(ctx, in.GatewayRevision); err != nil {
		return nil, err
	}
	if err = e.admitUpload(ctx, op, c); err != nil {
		return nil, err
	}
	if err = e.waitForInput(ctx, upload, in.InputBytes); err != nil {
		return nil, err
	}
	lock, err := lease(ctx, e.StateDir, upload, "input", true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	return e.prepareFiles(ctx, op, in, c)
}
func (e *Executor) admitUpload(ctx context.Context, op ops.Operation, c Configuration) error {
	guard, err := e.Store.AcquireHostLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = guard.Release() }()
	capacity, err := e.capacity(ctx, c)
	if err != nil {
		return err
	}
	_, err = e.Store.AdmitDropUpload(ctx, op.ID, c.Admission, capacity)
	if err != nil {
		return err
	}
	attempt, err := e.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil {
		return err
	}
	upload := attempt.AttemptOperationID
	raw, err := e.Store.ReadDropUploadEvidence(ctx, upload, false)
	if err == nil {
		var identity UploadFiles
		return json.Unmarshal(raw, &identity)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err = e.uploadStep(ctx, op, "files", "intent"); err != nil {
		return err
	}
	files, err := e.Files.setup(upload)
	if err != nil {
		return err
	}
	raw, err = json.Marshal(files)
	if err != nil {
		return err
	}
	if err = e.Store.RecordDropUploadFiles(ctx, op.ID, raw); err != nil {
		return err
	}
	return e.uploadStep(ctx, op, "files", "settled")
}
func (e *Executor) waitForInput(ctx context.Context, id string, size int64) error {
	idle := e.IdleTimeout
	if idle <= 0 {
		idle = 2 * time.Minute
	}
	timer := time.NewTimer(idle)
	defer timer.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	last := int64(0)
	for {
		u, err := e.Store.ReadDropUpload(ctx, id)
		if err != nil {
			return err
		}
		if u.CommittedLength == size {
			return nil
		}
		if u.CommittedLength > last {
			last = u.CommittedLength
			timer.Reset(idle)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return result.New(result.RecoveryRequired, nil)
		case <-ticker.C:
		}
	}
}
func (e *Executor) prepareFiles(ctx context.Context, op ops.Operation, in store.DropUploadInput, c Configuration) (json.RawMessage, error) {
	attempt, err := e.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	upload := attempt.AttemptOperationID
	u, err := e.Store.ReadDropUpload(ctx, upload)
	if err != nil {
		return nil, err
	}
	files, err := e.uploadFiles(ctx, upload)
	if err != nil {
		return nil, err
	}
	if err = e.uploadStep(ctx, op, "seal", "intent"); err != nil {
		return nil, err
	}
	seal, err := e.preparedSeal(ctx, op, upload, files, in, c)
	if err != nil {
		return nil, err
	}
	if err = e.uploadStep(ctx, op, "seal", "settled"); err != nil {
		return nil, err
	}
	if err = e.uploadStep(ctx, op, "preparation", "intent"); err != nil {
		return nil, err
	}
	if u.Preparation == nil {
		u, err = e.recordPreparation(ctx, op, upload, seal, c)
		if err != nil {
			return nil, err
		}
	}
	if u.Preparation == nil {
		return nil, refuse()
	}
	if err = e.uploadStep(ctx, op, "preparation", "settled"); err != nil {
		return nil, err
	}
	p := u.Preparation
	return json.Marshal(ops.DropPreparationReceipt{UploadID: upload, AttemptOperationID: upload, RecoveryOf: op.RecoveryOf, OperationID: op.ID, PlanID: op.SecretRef, PreparationDigest: u.PreparationDigest, SealDigest: p.SealDigest, TreeDigest: p.TreeDigest, Name: p.Name, Incarnation: p.Incarnation})
}
func (e *Executor) preparedSeal(ctx context.Context, op ops.Operation, upload string, files UploadFiles, in store.DropUploadInput, c Configuration) (Seal, error) {
	raw, err := e.Store.ReadDropUploadEvidence(ctx, upload, true)
	if err == nil {
		var s Seal
		if err = json.Unmarshal(raw, &s); err != nil {
			return s, err
		}
		return s, e.Files.verifySeal(ctx, upload, s)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return Seal{}, err
	}
	if err = e.materializationCapacity(ctx, upload, c); err != nil {
		return Seal{}, err
	}
	s, err := e.Files.extract(ctx, upload, files, in, c.Limits)
	if err != nil {
		return s, err
	}
	raw, err = json.Marshal(s)
	if err != nil {
		return s, err
	}
	return s, e.Store.RecordDropSeal(ctx, op.ID, raw)
}
func (e *Executor) recordPreparation(ctx context.Context, op ops.Operation, upload string, seal Seal, c Configuration) (store.DropUpload, error) {
	id, err := drop.NewIncarnation(rand.Reader)
	if err != nil {
		return store.DropUpload{}, err
	}
	guard, err := e.Store.AcquireHostLock(ctx)
	if err != nil {
		return store.DropUpload{}, err
	}
	defer func() { _ = guard.Release() }()
	current, err := e.configuration(ctx, op.Requester)
	if err != nil {
		return store.DropUpload{}, err
	}
	u, err := e.Store.ReadDropUpload(ctx, upload)
	if err != nil {
		return u, err
	}
	raw, err := json.Marshal(seal)
	if err != nil {
		return u, err
	}
	p := store.DropPreparation{UploadID: drop.UploadID(upload), Incarnation: id, SealDigest: hash(raw), TreeDigest: seal.Tree.Digest, ExpandedBytes: seal.Tree.ExpandedBytes, Files: int64(len(seal.Tree.Files)), Directories: int64(seal.Tree.Directories), CreatedAt: current.Admission.Now, TTL: c.TTL}
	if _, err = e.Store.RecordDropPreparation(ctx, op.ID, u.Version, p, current.Admission, c.Namespace); err != nil {
		return u, err
	}
	return e.Store.ReadDropUpload(ctx, upload)
}
func (e *Executor) uploadFiles(ctx context.Context, id string) (UploadFiles, error) {
	raw, err := e.Store.ReadDropUploadEvidence(ctx, id, false)
	if err != nil {
		return UploadFiles{}, err
	}
	var files UploadFiles
	err = json.Unmarshal(raw, &files)
	return files, err
}
func (e *Executor) materializationCapacity(ctx context.Context, id string, c Configuration) error {
	capacity, err := e.capacity(ctx, c)
	if err != nil {
		return err
	}
	return e.Store.CheckDropMaterialization(ctx, id, capacity)
}

func (e *Executor) capacity(ctx context.Context, c Configuration) (store.DropCapacity, error) {
	if e.ObserveCapacity != nil {
		return e.ObserveCapacity(ctx, c)
	}
	return e.Files.Capacity(c.ReserveBytes, c.ReserveInodes)
}

func (e *Executor) uploadStep(ctx context.Context, op ops.Operation, step, stage string) error {
	a, err := e.Store.ReadDropAttempt(ctx, op.ID)
	if err != nil {
		return err
	}
	return e.Store.AppendDropUploadEvent(ctx, op.ID, ops.DropUploadPayload{PlanID: op.SecretRef, UploadID: a.AttemptOperationID, Step: step, Stage: stage})
}
