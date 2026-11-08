package target

import (
	"fmt"
	"reflect"

	"github.com/ShaulLavo/brine/internal/data"
)

// PersistentDatabase is host-collected decision evidence. No client-supplied
// declaration, inode existence or active service substitutes for these facts.
type PersistentDatabase struct {
	Storage     *data.SQLiteStorageView              `json:"storage,omitempty"`
	Credentials Observation[data.CredentialEvidence] `json:"credentials"`
	Usage       Observation[data.StorageUsage]       `json:"usage"`
	Definitions []data.SQLiteSchemaDefinition        `json:"definitions"`
	Database    data.SQLiteDatabaseBinding           `json:"database"`
	Root        data.RootEvidence                    `json:"root"`
	Mapping     Observation[data.MappingEvidence]    `json:"mapping"`
	Retention   Observation[data.RetentionEvidence]  `json:"retention"`
	Schema      data.SQLiteSchemaObservation         `json:"schema"`
	Fenced      bool                                 `json:"fenced"`
}

func validatePersistentData(value []PersistentDatabase) error {
	if value == nil || len(value) > 16 {
		return fmt.Errorf("invalid persistent database evidence")
	}
	ids := map[data.DatabaseID]bool{}
	names := map[data.DatabaseName]bool{}
	for _, fact := range value {
		if err := fact.ValidateSQLiteStorage(); err != nil {
			return err
		}
		b := fact.Database
		if !data.ValidID(string(b.DatabaseID)) || !data.ValidID(string(b.IncarnationID)) || ids[b.DatabaseID] || names[b.Name] || b.DatabaseID != fact.Schema.DatabaseID {
			return fmt.Errorf("invalid persistent database identity")
		}
		ids[b.DatabaseID] = true
		names[b.Name] = true
		relative, err := data.RelativeDirectory(b.IncarnationID, b.DatabaseID)
		if err != nil || relative != b.RelativeDirectory {
			return fmt.Errorf("invalid persistent database path")
		}
		if err = observe("credentials", fact.Credentials, false, nil); err != nil {
			return err
		}
		if err = observe("usage", fact.Usage, false, nil); err != nil {
			return err
		}
		if err = observe("mapping", fact.Mapping, false, nil); err != nil {
			return err
		}
		if err = observe("retention", fact.Retention, false, nil); err != nil {
			return err
		}
		if err := validatePersistentSchema(fact.Schema); err != nil {
			return err
		}
	}
	return nil
}

// ValidateSQLiteStorage preserves the optional legacy shape, but never ignores
// malformed stronger evidence or a crossed duplicate root/mapping field.
func (f PersistentDatabase) ValidateSQLiteStorage() error {
	if f.Storage == nil {
		return nil
	}
	v := f.Storage
	if _, err := data.QualifySQLiteStorage(v.History, v.Current); err != nil {
		return fmt.Errorf("invalid SQLite storage evidence: %w", err)
	}
	if v.History.Database != f.Database || !reflect.DeepEqual(f.Root, v.Current.Root) || f.Mapping.Status != KnownStatus || f.Mapping.Value == nil || *f.Mapping.Value != v.History.RootQualification.Observation.Mapping {
		return fmt.Errorf("crossed SQLite storage evidence")
	}
	if f.Credentials.Value != nil && f.Credentials.Value.EpochID != v.History.Placement.EpochID {
		return fmt.Errorf("crossed SQLite storage epoch")
	}
	return nil
}

func validatePersistentSchema(schema data.SQLiteSchemaObservation) error {
	switch schema.State {
	case data.AllocatedEmpty, data.VerifiedEmpty, data.VerifiedSchema:
		if !data.ValidMarker(schema.Marker) || !data.ValidCatalogHash(schema.CatalogSHA256) || schema.UnknownReason != "" {
			return fmt.Errorf("invalid known schema evidence")
		}
	case data.Unknown:
		if schema.Marker != "" || schema.CatalogSHA256 != "" {
			return fmt.Errorf("invalid unknown schema evidence")
		}
	default:
		return fmt.Errorf("invalid schema observation state")
	}
	return nil
}
