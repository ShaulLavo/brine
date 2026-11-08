//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/store"
)

func (p DataPreparation) prepareAllocation(ctx context.Context, execution data.PersistentExecution, planned plan.Plan, desired policy.Desired) (err error) {
	if err = validateSQLiteAllocationPreparation(p, planned, desired); err != nil {
		return err
	}
	scopes, err := p.State.ReadCredentialScopes(ctx, planned.App)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	for _, scope := range scopes {
		if !sqliteAllocationContainsScope(planned, scope) {
			return data.ErrInvalid
		}
	}
	recorded, err := p.sqliteRecordedAllocation(ctx, execution.ExecutingOperationID, planned, desired)
	if err != nil {
		return err
	}
	if recorded {
		return p.State.RegisterSchemaDefinitions(ctx, planned.DataAllocations[0].Database.IncarnationID, desired.SchemaDefinitions)
	}
	if execution.ExecutingOperationID != execution.SourceOperationID {
		return data.ErrInvalid
	}
	qualified, err := p.sqliteQualificationEnabled(ctx, execution, planned, desired)
	if err != nil {
		return err
	}

	pull, cancel := context.WithTimeout(ctx, 2*time.Minute)
	_, err = p.Runner.Run(pull, "podman", "pull", data.MappingProbeImage)
	cancel()
	if err != nil {
		return err
	}
	probes := map[data.PersistentRoot]*sqliteRootProbe{}
	defer func() { err = errors.Join(err, closeSQLiteRootProbes(probes)) }()
	for _, frozen := range planned.PreparationRoots {
		if probes[frozen.Root] != nil {
			return data.ErrInvalid
		}
		probe, e := p.newSQLiteRootProbe(ctx, frozen.Root, *desired.Runtime, qualified)
		if e != nil {
			return e
		}
		probes[frozen.Root] = probe
		if probe.root.Device != frozen.Device || probe.root.Inode != frozen.Inode || probe.root.Filesystem != frozen.Filesystem || !probe.root.Admits(frozen.Root, desired.MinimumFreeDiskBytes) {
			return data.ErrInvalid
		}
	}
	for i, proposal := range planned.DataAllocations {
		if err = p.prepareSQLiteAllocation(ctx, execution, planned, desired.PolicyHash, desired.Databases[i], proposal, desired.BackupDestinations, probes[proposal.Database.Root]); err != nil {
			return err
		}
	}
	return p.State.RegisterSchemaDefinitions(ctx, planned.DataAllocations[0].Database.IncarnationID, desired.SchemaDefinitions)
}
func validateSQLiteAllocationPreparation(p DataPreparation, planned plan.Plan, desired policy.Desired) error {
	if p.State == nil || p.Runner == nil || desired.Runtime == nil || planned.MappingImage != data.MappingProbeImage || len(planned.DataAllocations) != len(desired.Databases) || len(planned.DataAllocations) == 0 {
		return data.ErrInvalid
	}
	for i, proposal := range planned.DataAllocations {
		destination := sqliteAllocationDestination(desired.Databases[i], desired.BackupDestinations)
		if !proposal.Valid(desired.Databases[i], destination) {
			return data.ErrInvalid
		}
	}
	return nil
}
func sqliteAllocationDestination(declaration data.SQLiteDatabase, destinations []data.Destination) data.Destination {
	for _, destination := range destinations {
		if destination.Reference == declaration.BackupDestination {
			return destination
		}
	}
	return data.Destination{}
}
func sqliteAllocationContainsScope(planned plan.Plan, scope store.CredentialScope) bool {
	for _, proposal := range planned.DataAllocations {
		if scope.Database == proposal.Database && scope.Replica == proposal.Replica && !scope.FenceHeld {
			return true
		}
	}
	return false
}
func (p DataPreparation) prepareSQLiteAllocation(ctx context.Context, execution data.PersistentExecution, planned plan.Plan, policyHash string, declaration data.SQLiteDatabase, proposal data.AllocationProposal, destinations []data.Destination, probe *sqliteRootProbe) (err error) {
	if probe == nil {
		return data.ErrInvalid
	}
	destination := sqliteAllocationDestination(declaration, destinations)
	if !proposal.Valid(declaration, destination) {
		return data.ErrInvalid
	}
	reserved, err := p.State.ReserveDatabase(ctx, store.DataReservation{App: planned.App, PolicyHash: policyHash, Database: declaration, Destination: destination, Proposed: &proposal})
	if err != nil {
		return err
	}
	if reserved.Database != proposal.Database || reserved.Replica != proposal.Replica {
		return data.ErrInvalid
	}
	history, err := p.State.AllocationHistory(ctx, reserved.Database.DatabaseID)
	if err != nil {
		return err
	}
	if history {
		return p.verifySQLiteUntouchedAllocation(ctx, reserved.Database)
	}
	if err = probe.recheck(ctx); err != nil {
		return err
	}
	directory, err := probe.held.PrepareDirectory(ctx, reserved.Database)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	receipt, err := directory.CaptureAllocation(ctx, reserved.Database)
	if err != nil {
		return err
	}

	if receipt.RootDevice != probe.root.Device || receipt.RootInode != probe.root.Inode {
		return data.ErrInvalid
	}
	receipt.RootProof = &probe.root
	receipt.MappingProof = &probe.mapping
	return p.recordSQLiteAllocation(ctx, execution, probe, directory, receipt)
}
func (p DataPreparation) verifySQLiteUntouchedAllocation(ctx context.Context, b data.SQLiteDatabaseBinding) error {
	receipt, err := p.State.ReadAllocation(ctx, b.DatabaseID)
	if err != nil {
		return err
	}
	if receipt == nil || data.ObserveSQLiteSchemaWithAllocation(ctx, b, nil, receipt).State != data.AllocatedEmpty {
		return data.ErrInvalid
	}
	return nil
}

func (p DataPreparation) allocationPrepared(ctx context.Context, planned plan.Plan, desired policy.Desired) (bool, error) {
	if p.State == nil || desired.Runtime == nil || len(planned.DataAllocations) == 0 || len(planned.DataAllocations) != len(desired.Databases) || planned.MappingImage != data.MappingProbeImage {
		return false, data.ErrInvalid
	}
	if p.Runner == nil {
		return false, data.ErrInvalid
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	raw, err := p.Runner.Run(probe, "podman", "image", "inspect", "--format={{json .RepoDigests}}", data.MappingProbeImage)
	cancel()
	if err != nil {
		return false, err
	}
	var digests []string
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &digests) != nil {
		return false, data.ErrInvalid
	}
	pinned := false
	for _, digest := range digests {
		if digest == data.MappingProbeImage {
			pinned = true
		}
	}
	if !pinned {
		return false, data.ErrInvalid
	}
	definitions, err := p.State.ReadSchemaDefinitions(ctx, planned.DataAllocations[0].Database.IncarnationID)
	if err != nil {
		return false, err
	}
	for _, expected := range desired.SchemaDefinitions {
		found := false
		for _, actual := range definitions {
			if actual == expected {
				found = true
			}
		}
		if !found {
			return false, data.ErrInvalid
		}
	}
	for i, proposal := range planned.DataAllocations {
		declaration := desired.Databases[i]
		var destination data.Destination
		for _, candidate := range desired.BackupDestinations {
			if candidate.Reference == declaration.BackupDestination {
				destination = candidate
			}
		}
		if !proposal.Valid(declaration, destination) {
			return false, data.ErrInvalid
		}
		reserved, err := p.State.ExistingDatabase(ctx, store.DataReservation{App: planned.App, Database: declaration, Destination: destination})
		if err != nil {
			return false, err
		}
		if reserved.Database != proposal.Database || reserved.Replica != proposal.Replica {
			return false, data.ErrInvalid
		}
		receipt, err := p.State.ReadAllocation(ctx, reserved.Database.DatabaseID)
		if err != nil {
			return false, err
		}
		if receipt == nil || receipt.RootProof == nil || receipt.MappingProof == nil {
			return false, data.ErrInvalid
		}
		root, err := data.InspectRoot(string(reserved.Database.Root))
		if err != nil {
			return false, err
		}
		proof := receipt.RootProof
		if root.Device != proof.Device || root.Inode != proof.Inode || root.Filesystem != proof.Filesystem || proof.Root != root.Root || !rootMatchesPreparation(root, planned.PreparationRoots) || !proof.Admits(root.Root, desired.MinimumFreeDiskBytes) || !receipt.MappingProof.Admits(*desired.Runtime, root) || receipt.MappingProof.Image != data.MappingProbeImage {
			return false, data.ErrInvalid
		}
		if data.ObserveSQLiteSchemaWithAllocation(ctx, reserved.Database, definitions, receipt).State != data.AllocatedEmpty {
			return false, data.ErrInvalid
		}
	}
	return ctx.Err() == nil, ctx.Err()
}

func rootMatchesPreparation(root data.RootEvidence, planned []data.RootEvidence) bool {
	for _, frozen := range planned {
		if root.Root == frozen.Root && root.Device == frozen.Device && root.Inode == frozen.Inode && root.Filesystem == frozen.Filesystem {
			return true
		}
	}
	return false
}

// A deploy remeasures mapping only after approval. Inventory reuses immutable
// preparation evidence without creating probe files or invoking containers.
func (p DataPreparation) verifyApprovedMapping(ctx context.Context, execution data.PersistentExecution, planned plan.Plan, desired policy.Desired) (probes map[data.PersistentRoot]*sqliteRootProbe, err error) {
	if p.Runner == nil || desired.Runtime == nil {
		return nil, data.ErrInvalid
	}
	qualified, err := p.sqliteQualificationEnabled(ctx, execution, planned, desired)
	if err != nil {
		return nil, err
	}
	recorded, err := p.sqliteRecordedDeployment(ctx, execution.ExecutingOperationID, planned, desired)
	if err != nil {
		return nil, err
	}
	probes = map[data.PersistentRoot]*sqliteRootProbe{}
	if recorded {
		return probes, nil
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, closeSQLiteRootProbes(probes))
		}
	}()
	for _, mount := range planned.DataMounts {
		if probes[mount.Database.Root] != nil {
			continue
		}
		receipt, e := p.State.ReadPreparationEvidence(ctx, mount.Database.DatabaseID)
		if e != nil {
			return probes, e
		}
		probe, e := p.newSQLiteRootProbe(ctx, mount.Database.Root, *desired.Runtime, qualified)
		if e != nil {
			return probes, e
		}
		probes[mount.Database.Root] = probe
		if !probe.root.Admits(mount.Database.Root, desired.MinimumFreeDiskBytes) || !sqliteRootSameReceiptRoot(probe.root, receipt) {
			return probes, data.ErrInvalid
		}
	}
	return probes, nil
}
