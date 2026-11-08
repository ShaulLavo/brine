package plan

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	SchemaStateUnknown         ConflictCode = "schema_state_unknown"
	SchemaIncompatible         ConflictCode = "schema_incompatible"
	SchemaRollbackIncompatible ConflictCode = "schema_rollback_incompatible"
	DataFenced                 ConflictCode = "data_fenced"
	DataMappingUnknown         ConflictCode = "data_mapping_unknown"
	BackupCredentialUnknown    ConflictCode = "backup_credential_unknown" //nolint:gosec // Public conflict code, not a credential value.
	BackupRetentionUnknown     ConflictCode = "backup_retention_unknown"
)

func persistentEvidence(in Input, p *Plan, add func(ConflictCode, string)) {
	facts := in.Snapshot.PersistentData
	if facts == nil || facts.Status != target.KnownStatus || facts.Value == nil || len(*facts.Value) != len(in.Desired.Databases) || len(in.Desired.Databases) == 0 {
		add(UnknownFacts, "databases")
		return
	}
	if len(in.Desired.SchemaCompatibility) != len(in.Desired.Databases) {
		add(SchemaCompatibilityRequired, "schema_compatibility")
	}
	seenDeclarations := map[data.DatabaseName]bool{}
	for _, declaration := range in.Desired.Databases {
		if seenDeclarations[declaration.Name] {
			add(SchemaCompatibilityRequired, "databases")
			continue
		}
		seenDeclarations[declaration.Name] = true
		persistentDatabaseEvidence(in, p, add, declaration, *facts.Value)
	}
}

// Every accepted token must have a retained immutable definition, including
// tokens other than the current schema. Ordering never implies compatibility.
func completeCompatibility(name data.DatabaseName, observation data.SQLiteSchemaObservation, c data.SQLiteSchemaCompatibility, definitions []data.SQLiteSchemaDefinition) bool {
	if !data.CompatibleSQLiteObservation(name, observation, c) || len(c.Accepts) > 128 {
		return false
	}
	registry := map[string]string{}
	for _, d := range definitions {
		if d.Database != name || !data.ValidMarker(d.Marker) || !data.ValidCatalogHash(d.CatalogSHA256) || registry[d.Marker] != "" {
			return false
		}
		registry[d.Marker] = d.CatalogSHA256
	}
	seen := map[string]bool{}
	for _, marker := range c.Accepts {
		if seen[marker] || registry[marker] == "" {
			return false
		}
		seen[marker] = true
	}
	return registry[observation.Marker] == observation.CatalogSHA256
}

func reviewedDatabaseDefinitions(in Input, name data.DatabaseName, retained []data.SQLiteSchemaDefinition) ([]data.SQLiteSchemaDefinition, error) {
	proposed := []data.SQLiteSchemaDefinition{}
	for _, definition := range in.Desired.SchemaDefinitions {
		if definition.Database == name {
			proposed = append(proposed, definition)
		}
	}
	return data.MergeSQLiteSchemaDefinitions(retained, proposed, in.Desired.SchemaArtifacts)
}

func persistentDatabaseEvidence(in Input, p *Plan, add func(ConflictCode, string), declaration data.SQLiteDatabase, facts []target.PersistentDatabase) {
	field := "databases." + string(declaration.Name)
	var fact *target.PersistentDatabase
	for i := range facts {
		candidate := &facts[i]
		if candidate.Database.Name == declaration.Name {
			fact = candidate
		}
	}
	if fact == nil {
		add(UnknownFacts, field)
		return
	}
	b := fact.Database

	reviewedDefinitions, err := reviewedDatabaseDefinitions(in, b.Name, fact.Definitions)
	if err != nil {
		add(SchemaIncompatible, field+".definitions")
	}

	if b.Root != declaration.PersistentRoot || b.MountPath != declaration.MountPath || b.Filename != declaration.Filename || !slices.Contains(in.Desired.PersistentRoots, b.Root) {
		add(PersistentRootDenied, field)
		return
	}
	persistentStorageEvidence(in, fact, field, add)
	var destination *data.Destination
	for i := range in.Desired.BackupDestinations {
		if in.Desired.BackupDestinations[i].Reference == declaration.BackupDestination {
			destination = &in.Desired.BackupDestinations[i]
		}
	}
	protectedRetention := false
	for _, e := range in.Desired.BackupRetention {
		if fact.Retention.Value != nil && e == *fact.Retention.Value {
			protectedRetention = true
		}
	}
	if !protectedRetention || destination == nil || fact.Retention.Status != target.KnownStatus || fact.Retention.Value == nil || !fact.Retention.Value.Admits(*destination, fact.Schema.ObservedAt) {
		add(BackupRetentionUnknown, field+".retention")
	}
	if fact.Credentials.Status != target.KnownStatus || fact.Credentials.Value == nil || !fact.Credentials.Value.Admits(b.ReplicaBindingID, in.Desired.PolicyHash, fact.Schema.ObservedAt, time.Minute) || destination == nil || fact.Credentials.Value.Destination != declaration.BackupDestination || fact.Credentials.Value.Reference != destination.CredentialRef {
		add(BackupCredentialUnknown, field+".credentials")
	} else {
		p.DataCredentials = append(p.DataCredentials, *fact.Credentials.Value)
	}
	if fact.Fenced && p.Lifecycle != ReviseReplica {
		add(DataFenced, field)
	}
	persistentSchemaEvidence(in, fact, reviewedDefinitions, field, add)

	observed := fact.Schema
	observed.ObservedAt = time.Time{} // Clock is retained in frozen inputs, not decision hash material.
	p.DataSchemas = append(p.DataSchemas, observed)
	p.DataMounts = append(p.DataMounts, data.Mount{Database: b, HostPath: filepath.Join(string(b.Root), b.RelativeDirectory), ContainerPath: b.MountPath, BindingID: b.ReplicaBindingID})
}

func persistentSchemaEvidence(in Input, fact *target.PersistentDatabase, definitions []data.SQLiteSchemaDefinition, field string, add func(ConflictCode, string)) {
	if fact.Schema.State == data.Unknown {
		add(SchemaStateUnknown, field+".schema")
		return
	}
	if !persistentCompatibility(fact, in.Desired.SchemaCompatibility, definitions) {
		add(SchemaIncompatible, field+".schema")
	}
	for _, release := range in.State.Releases {
		if release.App != string(in.Desired.Name) {
			continue
		}
		if !persistentCompatibility(fact, release.Desired.SchemaCompatibility, definitions) {
			add(SchemaRollbackIncompatible, field+".schema")
		}
	}
}
func persistentCompatibility(fact *target.PersistentDatabase, sets []data.SQLiteSchemaCompatibility, definitions []data.SQLiteSchemaDefinition) bool {
	count := 0
	compatible := false
	for _, c := range sets {
		if c.Database != fact.Database.Name {
			continue
		}
		count++
		compatible = completeCompatibility(fact.Database.Name, fact.Schema, c, definitions)
	}
	return count == 1 && compatible
}

func persistentStorageEvidence(in Input, fact *target.PersistentDatabase, field string, add func(ConflictCode, string)) {
	if fact.Storage == nil {
		if !fact.Root.Admits(fact.Database.Root, in.Desired.MinimumFreeDiskBytes) {
			add(InsufficientDisk, field+".root")
		}
		if in.Desired.Runtime == nil || fact.Mapping.Status != target.KnownStatus || fact.Mapping.Value == nil || !fact.Mapping.Value.Admits(*in.Desired.Runtime, fact.Root) {
			add(DataMappingUnknown, field+".mapping")
		}
		return
	}
	if fact.ValidateSQLiteStorage() != nil || !sqliteStoragePlanScope(in, fact.Storage.History) {
		add(UnknownFacts, field+".storage")
		return
	}
	if fact.Storage.AdmitRoot(fact.Database.Root, in.Desired.MinimumFreeDiskBytes) != nil {
		add(InsufficientDisk, field+".root")
	}
	if in.Desired.Runtime == nil || fact.Storage.AdmitMapping(*in.Desired.Runtime) != nil {
		add(DataMappingUnknown, field+".mapping")
	}
}

func sqliteStoragePlanScope(in Input, history data.SQLiteStorageHistory) bool {
	q := history.RootQualification
	if q.App != string(in.Desired.Name) || q.TargetSHA256 != strings.TrimPrefix(hashJSON(in.Snapshot.Identity), "sha256:") {
		return false
	}
	for _, release := range in.State.Releases {
		if release.App != q.App || release.ID != history.Placement.ReleaseID {
			continue
		}
		// CurrentRelease deliberately excludes PlanID from JSON cloning. Store
		// joins that exact plan; admission joins the immutable release ID and bytes
		// of its desired state rather than depending on a discarded private field.
		desired, err := release.Desired.CanonicalBytes()
		return err == nil && q.DesiredHash == hash(desired) && q.PolicyHash == release.Desired.PolicyHash
	}
	return false
}
