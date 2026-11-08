//go:build linux

package host

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/store"
)

// This owner never reacquires the host lock. Qualification is available only
// when both ordinary probes run through these retained descriptors.
type sqliteRootProbe struct {
	held    *data.SQLiteRootHandle
	key     data.SQLiteFileIdentity
	boot    string
	root    data.RootEvidence
	mapping data.MappingEvidence
}

func sqliteRootBootID() (string, error) {
	file, err := os.Open("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(file, 38))
	err = errors.Join(err, file.Close())
	if err != nil {
		return "", err
	}
	if len(raw) != 37 || raw[36] != '\n' || !data.ValidSQLiteBootID(string(raw[:36])) {
		return "", data.ErrInvalid
	}
	return string(raw[:36]), nil
}
func (p DataPreparation) newSQLiteRootProbe(ctx context.Context, root data.PersistentRoot, runtime data.RuntimeIdentity, qualified bool) (result *sqliteRootProbe, err error) {
	h, err := data.RetainSQLiteRoot(ctx, string(root))
	if err != nil {
		return nil, err
	}
	result = &sqliteRootProbe{held: h}
	defer func() {
		if err != nil {
			err = errors.Join(err, h.Close())
		}
	}()
	if qualified && p.ProbeRoot == nil && p.ProbeMapping == nil {
		if err = result.beginIdentity(); err != nil {
			return nil, err
		}
	}
	if p.ProbeRoot != nil {
		result.root, err = p.ProbeRoot(ctx, string(root))
	} else {
		result.root, err = h.Probe(ctx)
	}
	if err != nil {
		return nil, err
	}
	if result.root.Root != root || result.root.Device != h.Location().Device || result.root.Inode != h.Location().Inode {
		return nil, data.ErrInvalid
	}
	if p.ProbeMapping != nil {
		result.mapping, err = p.ProbeMapping(ctx, p.Runner, result.root, runtime)
	} else {
		result.mapping, err = inventory.ProbeDataMappingHeld(ctx, p.Runner, h, result.root, runtime)
	}
	if err != nil {
		return nil, err
	}
	if result.mapping.Image != data.MappingProbeImage || !result.mapping.Admits(runtime, result.root) {
		return nil, data.ErrInvalid
	}
	return result, result.recheck(ctx)
}
func (p *sqliteRootProbe) beginIdentity() error {
	key, err := sqliteChangeCaptureFileIdentity(p.held.File())
	// Only the initial unsupported observation may omit qualification. Once a
	// key is captured, every role and subsequent check is mandatory.
	if errors.Is(err, errSQLiteStagingLimit) {
		return nil
	}
	if err != nil {
		return err
	}
	p.key = key
	p.boot, err = sqliteRootBootID()
	return err
}
func (p *sqliteRootProbe) recheck(ctx context.Context) error {
	if err := p.held.Recheck(ctx); err != nil {
		return err
	}
	if p.key == (data.SQLiteFileIdentity{}) {
		return nil
	}
	key, err := sqliteChangeCaptureFileIdentity(p.held.File())
	if err != nil || key != p.key {
		return errors.Join(data.ErrInvalid, err)
	}
	boot, err := sqliteRootBootID()
	if err != nil || boot != p.boot {
		return errors.Join(data.ErrInvalid, err)
	}
	return nil
}
func (p *sqliteRootProbe) observation(ctx context.Context, b data.SQLiteDatabaseBinding) (data.SQLiteRootObservation, *data.SQLiteRootDirectory, error) {
	var out data.SQLiteRootObservation
	if p.key == (data.SQLiteFileIdentity{}) {
		return out, nil, nil
	}
	directory, err := p.held.RetainDirectory(b)
	if err != nil {
		return out, nil, err
	}
	out, err = p.observeDirectory(ctx, directory)
	if err != nil {
		return out, nil, errors.Join(err, directory.Close())
	}
	return out, directory, nil
}
func (p *sqliteRootProbe) observeDirectory(ctx context.Context, directory *data.SQLiteRootDirectory) (data.SQLiteRootObservation, error) {
	var out data.SQLiteRootObservation
	key, err := sqliteChangeCaptureFileIdentity(directory.File())
	if err != nil {
		return out, err
	}
	out = data.SQLiteRootObservation{BootID: p.boot, Root: p.root, Mapping: p.mapping, RootLocation: p.held.Location(), RootKey: p.key, Directory: directory.Location(), DirectoryKey: key, CapturedAt: time.Now().UTC()}
	if !out.Valid() {
		return out, data.ErrInvalid
	}
	return out, directory.Recheck(ctx)
}

func closeSQLiteRootProbes(probes map[data.PersistentRoot]*sqliteRootProbe) (err error) {
	for _, p := range probes {
		err = errors.Join(err, p.held.Close())
	}
	return err
}
func (p DataPreparation) sqliteQualificationEnabled(ctx context.Context, execution data.PersistentExecution, planned plan.Plan, desired policy.Desired) (bool, error) {
	enabled, err := p.State.SQLiteRootQualificationProducer(ctx, execution, planned, desired)
	if err != nil {
		return false, err
	}
	if p.ProbeRoot != nil || p.ProbeMapping != nil {
		return false, nil
	}
	return enabled, nil
}

func sqliteRootRecheckObservation(ctx context.Context, p *sqliteRootProbe, directory *data.SQLiteRootDirectory, o data.SQLiteRootObservation) error {
	if err := p.recheck(ctx); err != nil {
		return err
	}
	if err := directory.Recheck(ctx); err != nil {
		return err
	}
	key, err := sqliteChangeCaptureFileIdentity(directory.File())
	if err != nil || key != o.DirectoryKey || directory.Location() != o.Directory {
		return errors.Join(data.ErrInvalid, err)
	}
	return nil
}
func (p DataPreparation) recordSQLiteAllocation(ctx context.Context, execution data.PersistentExecution, probe *sqliteRootProbe, directory *data.SQLiteRootDirectory, receipt data.AllocationReceipt) error {
	if probe.key == (data.SQLiteFileIdentity{}) {
		return p.State.RecordAllocation(ctx, receipt)
	}
	observed, err := probe.observeDirectory(ctx, directory)
	if err != nil {
		return err
	}
	if observed.Directory.Device != receipt.DirectoryDevice || observed.Directory.Inode != receipt.DirectoryInode {
		return data.ErrInvalid
	}
	if err = sqliteRootRecheckObservation(ctx, probe, directory, observed); err != nil {
		return err
	}
	_, err = p.State.RecordSQLiteAllocationQualification(ctx, execution, receipt, observed)
	return errors.Join(err, sqliteRootRecheckObservation(ctx, probe, directory, observed))
}

// Exact lost-result readback happens before another pull or probe. It rechecks
// retained physical identities but never recaptures an old probe generation.
func (p DataPreparation) sqliteRecordedAllocation(ctx context.Context, operation string, planned plan.Plan, desired policy.Desired) (bool, error) {
	if p.ProbeRoot != nil || p.ProbeMapping != nil {
		return false, nil
	}
	found := 0
	for _, proposal := range planned.DataAllocations {
		q, err := p.State.ReadSQLiteRootQualification(ctx, operation, proposal.Database.DatabaseID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if q.PlanID != planned.Hash || q.Origin != "allocation" {
			return false, data.ErrInvalid
		}
		if err = sqliteRecheckRecordedRoot(ctx, proposal.Database, q.Observation, desired.MinimumFreeDiskBytes); err != nil {
			return false, err
		}
		found++
	}
	if found != 0 && found != len(planned.DataAllocations) {
		return false, data.ErrInvalid
	}
	return found != 0, nil
}
func sqliteRecheckRecordedRoot(ctx context.Context, b data.SQLiteDatabaseBinding, o data.SQLiteRootObservation, minimum uint64) (err error) {
	h, err := data.RetainSQLiteRoot(ctx, string(b.Root))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, h.Close()) }()
	fresh, err := h.Evidence(ctx)
	if err != nil || fresh.Root != o.Root.Root || fresh.Filesystem != o.Root.Filesystem || fresh.FreeBytes < minimum || fresh.FreeInodes == 0 {
		return errors.Join(data.ErrInvalid, err)
	}
	probe := &sqliteRootProbe{held: h, key: o.RootKey, boot: o.BootID}
	if h.Location() != o.RootLocation {
		return data.ErrInvalid
	}
	d, err := h.RetainDirectory(b)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	return sqliteRootRecheckObservation(ctx, probe, d, o)
}

func sqliteRootSameReceiptRoot(root data.RootEvidence, receipt *data.AllocationReceipt) bool {
	return receipt != nil && receipt.RootProof != nil && root.Device == receipt.RootDevice && root.Inode == receipt.RootInode && root.Root == receipt.RootProof.Root
}

// No caller may use a newly measured baseline to adopt a protected activation
// by device/inode equality. That stronger connection belongs to the next unit.
func (p DataPreparation) recordSQLiteDeploymentRoot(ctx context.Context, execution data.PersistentExecution, probe *sqliteRootProbe, b data.SQLiteDatabaseBinding) (err error) {
	o, d, err := probe.observation(ctx, b)
	if err != nil || d == nil {
		return err
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	if err = sqliteRootRecheckObservation(ctx, probe, d, o); err != nil {
		return err
	}
	_, err = p.State.RecordSQLiteDeploymentQualification(ctx, execution, b.DatabaseID, o)
	return errors.Join(err, sqliteRootRecheckObservation(ctx, probe, d, o))
}

func (p DataPreparation) recordSQLiteDeploymentRoots(ctx context.Context, execution data.PersistentExecution, planned plan.Plan, probes map[data.PersistentRoot]*sqliteRootProbe) error {
	for _, mount := range planned.DataMounts {
		probe := probes[mount.Database.Root]
		if probe == nil {
			continue
		}
		if err := p.recordSQLiteDeploymentRoot(ctx, execution, probe, mount.Database); err != nil {
			return err
		}
	}
	return nil
}
func (p DataPreparation) sqliteRecordedDeployment(ctx context.Context, operation string, planned plan.Plan, desired policy.Desired) (bool, error) {
	if p.ProbeRoot != nil || p.ProbeMapping != nil {
		return false, nil
	}
	found := 0
	for _, mount := range planned.DataMounts {
		q, err := p.State.ReadSQLiteRootQualification(ctx, operation, mount.Database.DatabaseID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if q.PlanID != planned.Hash || q.Origin != "release_baseline" {
			return false, data.ErrInvalid
		}
		if err = sqliteRecheckRecordedRoot(ctx, mount.Database, q.Observation, desired.MinimumFreeDiskBytes); err != nil {
			return false, err
		}
		found++
	}
	if found != 0 && found != len(planned.DataMounts) {
		return false, data.ErrInvalid
	}
	return found != 0, nil
}
