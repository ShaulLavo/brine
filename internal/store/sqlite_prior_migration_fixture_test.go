//go:build linux

package store

import (
	"context"
	"testing"
)

func TestPriorSchemaFixtureRemovesLaterRemovalAndDropObjects(t *testing.T) {
	s := openTest(t)
	dropSQLitePreparationMigrationFixture(t, t.Context(), s)
	var count int
	err := s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE
 name GLOB 'data_sqlite_archive_*' OR name GLOB 'data_sqlite_retire_*' OR
 name GLOB 'data_sqlite_prep*' OR name GLOB 'drop_*'`).Scan(&count)
	if err != nil || count != 0 {
		t.Fatal("old-schema fixture retained later objects", count, err)
	}
	if _, err = s.db.ExecContext(t.Context(), "UPDATE schema_version SET version=34"); err != nil {
		t.Fatal(err)
	}
	if err = s.migrate(t.Context()); err != nil {
		t.Fatal("genuine predecessor cannot migrate forward", err)
	}
	if err = s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&count); err != nil || count != 0 {
		t.Fatal("rewind or migration broke foreign keys", count, err)
	}
}

func dropSQLitePreparationMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	makeExactV35DropFixture(t, s)
	statements := []string{"DROP TRIGGER data_fences_sqlite_preparation_release"}
	for _, table := range []string{"data_sqlite_task_settlements", "data_sqlite_abandon_stops", "data_sqlite_consumer_completions", "data_sqlite_point_consumers", "data_sqlite_prepared_points", "data_sqlite_preparation_events", "data_sqlite_preparations", "data_sqlite_task_inputs"} {
		statements = append(statements, "DROP TABLE "+table)
	}
	for _, statement := range append(statements, "DELETE FROM transitions WHERE kind IN ('sqlite_prepare','sqlite_prepare_abandon')") {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

func dropEngineMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	dropNativeTransitionMigrationFixture(t, ctx, s)
	for _, table := range []string{"data_engine_runtime_commits", "data_engine_modules", "data_engine_schemas", "data_engine_kinds"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
}

func dropNativeTransitionMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	dropNativeCaptureMigrationFixture(t, ctx, s)
	for _, table := range []string{"data_native_epoch_materials", "data_engine_transition_events", "data_native_epochs", "data_engine_transition_inputs"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
}

func dropNativeCaptureMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	dropNativeMaterialActivationMigrationFixture(t, ctx, s)
	for _, table := range []string{"data_native_backup_inspection_workspace_disposals", "data_native_backup_inspection_workspaces", "data_native_material_receipts", "data_native_material_inputs", "data_native_archive_replays", "data_native_backup_resolution_events", "data_native_backup_resolutions", "data_native_upload_descriptors", "data_native_prepared_frontend_stops", "data_native_prepared_routes", "data_native_prepared_upload_intents", "data_native_backup_initialization_events", "data_native_initial_owners", "data_native_prepared_point_bundles", "data_native_recovery_inputs", "data_native_archive_tree_events", "data_native_archive_dependencies", "data_native_archive_trees", "data_native_live_restore_targets", "data_native_live_restore_completion_proofs", "data_native_live_restore_target_proofs", "data_native_live_restore_events", "data_native_live_restore_claims", "data_native_live_restore_plans", "data_native_live_restore_resolutions", "data_native_archive_claims", "data_native_archive_verifications", "data_native_live_restore_code_intents"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Fatal(err)
		}
	}
	dropManagedAndPublicationMigrationFixture(t, ctx, s)
	for _, table := range []string{"data_native_repository_leases", "data_native_repository_init_events", "data_native_recovery_retentions", "data_native_recovery_deliveries", "data_native_backup_revision_events", "data_native_backup_revision_claims", "data_native_backup_revision_plans", "data_native_backup_policies", "data_native_capture_events", "data_native_capture_inputs", "data_native_checkpoints", "data_native_repository_results", "data_native_repository_intents", "data_native_verified_point_bundles", "data_native_verified_points", "data_native_point_consumers", "data_native_prepared_points", "data_native_preparation_events", "data_native_preparations", "data_native_task_inputs"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM transitions WHERE kind IN ('native_capture','native_restore_test','native_prepare')"); err != nil {
		t.Fatal(err)
	}
}

func dropManagedAndPublicationMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	for _, table := range []string{"data_native_initial_stage_events", "data_native_initial_stage_intents", "data_module_publication_effect_events", "data_module_publication_effects", "data_module_publication_approvals", "data_module_publication_target_intents", "data_engine_route_heads", "data_engine_route_states", "data_engine_desired_heads", "data_engine_desired_states", "data_engine_frontend_heads", "data_engine_frontend_permits", "data_engine_preparations", "data_module_publication_resolutions", "data_module_publication_proofs", "data_module_publication_cursor_records", "data_module_publication_cursors", "data_module_publication_claims", "data_module_publication_reviews"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM transitions WHERE kind IN ('module_publish_apply','module_publish_resolve')"); err != nil {
		t.Fatal(err)
	}
}

func dropNativeMaterialActivationMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	dropCDNMigrationFixture(t, ctx, s)
	for _, table := range []string{"data_native_material_activations", "data_native_material_activation_plans"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
}

func dropCDNMigrationFixture(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	dropSQLitePreparationMigrationFixture(t, ctx, s)
	if _, err := s.db.ExecContext(ctx, "DROP TABLE udp_reservations"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER cdn_reserved_app"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"cdn_reservations", "cdn_effects", "cdn_evidence", "cdn_heads", "cdn_revisions", "cdn_sessions", "cdn_plans"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
}
