package store

import (
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type sqliteChangeBudgetIdentity struct {
	Budget  sqliteswap.ResourceBudget
	Device  uint64
	MountID uint64
}
type sqliteChangeSchemaIdentity struct {
	State         data.SchemaState
	DatabaseID    data.DatabaseID
	Marker        string
	CatalogSHA256 string
	UnknownReason string
}
type sqliteChangeProofIdentity struct {
	Construction    *sqliteswap.ConstructionObservation
	Budget          *sqliteChangeBudgetIdentity
	Prefix          *SQLiteChangePrefixObservation
	SourceSchema    sqliteChangeSchemaIdentity
	CandidateSchema sqliteChangeSchemaIdentity
	Proof           sqliteChangeFilesystemIdentity
}
type sqliteChangeFilesystemIdentity struct {
	LiveParent         sqliteswap.Parent
	StagedParent       sqliteswap.Parent
	PreservedParent    sqliteswap.Parent
	Layout             sqliteswap.LayoutState
	Source             sqliteswap.BundleSeal
	Candidate          *sqliteswap.CandidateSeal
	Durability         SQLiteChangeDurability
	ConstructionAbsent bool
	UnitSHA256         string
}

func stableSQLiteChangeProof(o SQLiteChangeObservation) sqliteChangeProofIdentity {
	var budget *sqliteChangeBudgetIdentity
	if o.Budget != nil {
		budget = &sqliteChangeBudgetIdentity{Budget: o.Budget.Budget, Device: o.Budget.Device, MountID: o.Budget.MountID}
	}
	return sqliteChangeProofIdentity{Construction: o.Construction, Budget: budget, Prefix: o.NewPrefix, SourceSchema: stableSQLiteChangeSchema(o.Host.Schema), CandidateSchema: stableSQLiteChangeSchema(o.CandidateSchema), Proof: sqliteChangeFilesystemIdentity{LiveParent: o.Layout.LiveParent, StagedParent: o.Layout.StagedParent, PreservedParent: o.Layout.PreservedParent, Layout: sqliteswap.Classify(o.Layout, o.Locations), Source: o.Source, Candidate: o.Candidate, Durability: o.Durability, ConstructionAbsent: o.ConstructionAbsent, UnitSHA256: o.UnitSHA256}}
}
func stableSQLiteChangeSchema(o data.SQLiteSchemaObservation) sqliteChangeSchemaIdentity {
	return sqliteChangeSchemaIdentity{State: o.State, DatabaseID: o.DatabaseID, Marker: o.Marker, CatalogSHA256: o.CatalogSHA256, UnknownReason: o.UnknownReason}
}
