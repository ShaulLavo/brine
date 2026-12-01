package store

import (
	"context"
	"database/sql"
	"strings"
)

// These helpers define the frozen v37 catalog until the baseline cutover.
func migrateManagedPreparations(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE data_engine_preparations(binding_id TEXT PRIMARY KEY REFERENCES data_replica_bindings(id),plan_id TEXT NOT NULL REFERENCES plans(id),operation_id TEXT NOT NULL REFERENCES operations(id),engine_port INTEGER NOT NULL UNIQUE CHECK(engine_port BETWEEN 1024 AND 65535),frontend_port INTEGER,canonical BLOB NOT NULL CHECK(length(canonical)<=4096));
 CREATE UNIQUE INDEX data_engine_preparations_frontend ON data_engine_preparations(frontend_port) WHERE frontend_port IS NOT NULL;
 CREATE TRIGGER data_engine_preparations_no_update BEFORE UPDATE ON data_engine_preparations BEGIN SELECT RAISE(ABORT,'immutable engine preparation'); END;
 CREATE TRIGGER data_engine_preparations_no_delete BEFORE DELETE ON data_engine_preparations BEGIN SELECT RAISE(ABORT,'immutable engine preparation'); END;`)
	return err
}

func migrateManagedFrontendPermits(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE data_engine_frontend_permits(operation_id TEXT PRIMARY KEY REFERENCES operations(id),app TEXT NOT NULL,plan_id TEXT NOT NULL REFERENCES plans(id),binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id),canonical BLOB NOT NULL CHECK(length(canonical)<=4096));
 CREATE TABLE data_engine_frontend_heads(app TEXT PRIMARY KEY,operation_id TEXT NOT NULL REFERENCES data_engine_frontend_permits(operation_id));
 CREATE TRIGGER data_engine_frontend_permits_no_update BEFORE UPDATE ON data_engine_frontend_permits BEGIN SELECT RAISE(ABORT,'immutable frontend permit'); END;
 CREATE TRIGGER data_engine_frontend_permits_no_delete BEFORE DELETE ON data_engine_frontend_permits BEGIN SELECT RAISE(ABORT,'immutable frontend permit'); END;`)
	return err
}

func migrateManagedDesired(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE data_engine_desired_states(binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id),revision INTEGER NOT NULL CHECK(revision>0),plan_id TEXT NOT NULL REFERENCES plans(id),operation_id TEXT NOT NULL REFERENCES operations(id),canonical BLOB NOT NULL CHECK(length(canonical)<=4096),PRIMARY KEY(binding_id,revision));
 CREATE TABLE data_engine_desired_heads(binding_id TEXT PRIMARY KEY REFERENCES data_replica_bindings(id),revision INTEGER NOT NULL,FOREIGN KEY(binding_id,revision) REFERENCES data_engine_desired_states(binding_id,revision));
 CREATE TRIGGER data_engine_desired_states_no_update BEFORE UPDATE ON data_engine_desired_states BEGIN SELECT RAISE(ABORT,'immutable desired state'); END;
 CREATE TRIGGER data_engine_desired_states_no_delete BEFORE DELETE ON data_engine_desired_states BEGIN SELECT RAISE(ABORT,'immutable desired state'); END;`)
	return err
}

func migrateManagedRoutes(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE data_engine_route_states(app TEXT NOT NULL,binding_id TEXT NOT NULL REFERENCES data_replica_bindings(id),revision INTEGER NOT NULL CHECK(revision>0),plan_id TEXT NOT NULL REFERENCES plans(id),operation_id TEXT NOT NULL REFERENCES operations(id),canonical BLOB NOT NULL CHECK(length(canonical)<=4096),PRIMARY KEY(app,revision));
 CREATE TABLE data_engine_route_heads(app TEXT PRIMARY KEY,revision INTEGER NOT NULL,FOREIGN KEY(app,revision) REFERENCES data_engine_route_states(app,revision));
 CREATE TRIGGER data_engine_route_states_no_update BEFORE UPDATE ON data_engine_route_states BEGIN SELECT RAISE(ABORT,'immutable route state'); END;
 CREATE TRIGGER data_engine_route_states_no_delete BEFORE DELETE ON data_engine_route_states BEGIN SELECT RAISE(ABORT,'immutable route state'); END;`)
	return err
}

func migrateNativeMaterialActivation(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE data_native_material_activation_plans(id TEXT PRIMARY KEY,canonical BLOB NOT NULL CHECK(length(canonical)<=16384));
 CREATE TABLE data_native_material_activations(plan_id TEXT PRIMARY KEY REFERENCES data_native_material_activation_plans(id),binding_id TEXT NOT NULL,version INTEGER NOT NULL,canonical BLOB NOT NULL,UNIQUE(binding_id,version));
 CREATE TRIGGER data_native_material_activation_plans_no_update BEFORE UPDATE ON data_native_material_activation_plans BEGIN SELECT RAISE(ABORT,'immutable activation plan'); END;
 CREATE TRIGGER data_native_material_activation_plans_no_delete BEFORE DELETE ON data_native_material_activation_plans BEGIN SELECT RAISE(ABORT,'retained activation plan'); END;
 CREATE TRIGGER data_native_material_activations_no_update BEFORE UPDATE ON data_native_material_activations BEGIN SELECT RAISE(ABORT,'immutable activation receipt'); END;
 CREATE TRIGGER data_native_material_activations_no_delete BEFORE DELETE ON data_native_material_activations BEGIN SELECT RAISE(ABORT,'retained activation receipt'); END;
 UPDATE schema_version SET version=30;`)
	return err
}

type publicationProofKind string

const (
	publicationDescriptorProof           publicationProofKind = "descriptor"
	publicationRestoreProof              publicationProofKind = "staging_restore"
	publicationPreflightProof            publicationProofKind = "preflight"
	publicationReceiptProof              publicationProofKind = "publication_receipt"
	publicationVerificationProof         publicationProofKind = "target_verification"
	publicationCheckpointProof           publicationProofKind = "target_checkpoint"
	publicationMaterialProof             publicationProofKind = "target_material"
	publicationRecoveryProof             publicationProofKind = "recovery_release"
	publicationDependenciesProof         publicationProofKind = "retained_dependencies"
	publicationDisposalProof             publicationProofKind = "staging_disposal"
	publicationCompletionProof           publicationProofKind = "completion"
	publicationGuestReviewProof          publicationProofKind = "guest_review"
	publicationSchemaProof               publicationProofKind = "schema_requirements"
	publicationPreservationProof         publicationProofKind = "source_preservation"
	publicationTransitionTargetProof     publicationProofKind = "transition_target"
	publicationTransitionCompletionProof publicationProofKind = "transition_completion"
)

func publicationProofKinds() []publicationProofKind {
	return []publicationProofKind{publicationDescriptorProof, publicationRestoreProof, publicationPreflightProof, publicationReceiptProof, publicationVerificationProof, publicationCheckpointProof, publicationMaterialProof, publicationRecoveryProof, publicationDependenciesProof, publicationDisposalProof, publicationCompletionProof, publicationGuestReviewProof, publicationSchemaProof, publicationPreservationProof, publicationTransitionTargetProof, publicationTransitionCompletionProof}
}

func publicationProofKindConstraint() string {
	kinds := publicationProofKinds()
	quoted := make([]string, len(kinds))
	for i, kind := range kinds {
		quoted[i] = "'" + string(kind) + "'"
	}
	return strings.Join(quoted, ",")
}
