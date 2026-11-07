package store

import (
	"context"
	"database/sql"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
)

func registerReviewedReleaseDefinitions(ctx context.Context, tx *sql.Tx, p plan.Plan, d policy.Desired) error {
	if len(p.DataMounts) == 0 {
		return nil
	}
	incarnation := p.DataMounts[0].Database.IncarnationID
	retained, err := readSchemaDefinitions(ctx, tx, incarnation)
	if err != nil {
		return err
	}
	merged, err := data.MergeSQLiteSchemaDefinitions(retained, d.SchemaDefinitions, d.SchemaArtifacts)
	if err != nil {
		return ErrConflict
	}
	for _, definition := range merged {
		if err = registerReviewedDefinition(ctx, tx, incarnation, definition, p); err != nil {
			return err
		}
	}
	return nil
}
func registerReviewedDefinition(ctx context.Context, tx *sql.Tx, incarnation data.AppIncarnationID, definition data.SQLiteSchemaDefinition, p plan.Plan) error {
	for _, mount := range p.DataMounts {
		if mount.Database.Name != definition.Database || mount.Database.IncarnationID != incarnation {
			continue
		}
		var active int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM data_active_incarnations a JOIN data_databases d ON d.incarnation_id=a.incarnation_id WHERE a.app=? AND a.incarnation_id=? AND d.id=?", p.App, incarnation, mount.Database.DatabaseID).Scan(&active)
		if err != nil || active != 1 {
			return ErrConflict
		}
		return registerSchema(ctx, tx, mount.Database.DatabaseID, definition.Marker, definition.CatalogSHA256)
	}
	return ErrConflict
}
