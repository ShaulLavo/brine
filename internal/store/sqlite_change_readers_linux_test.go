//go:build linux

package store

import (
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

func TestSQLiteChangeProtectedReadersAndArchiveOverlay(t *testing.T) {
	r := newChangeFixture(t)
	if _, err := r.journal.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := r.installCandidate()
	if _, err := r.journal.Complete(t.Context(), next, SQLiteChangeCompletionAccess{EpochAccessID: r.physical.observation.NewPrefix.AccessID, SourceCredentialVersion: 1}); err != nil {
		t.Fatal(err)
	}
	candidate, err := r.fx.s.ArchiveCandidate(t.Context(), r.fx.app)
	if err != nil || len(candidate.Databases) != 1 {
		t.Fatal("protected archive candidate", err)
	}
	database, ok := candidate.Databases[0].SQLite()
	if !ok || database.Allocation == nil || database.Allocation.DirectoryInode != r.physical.observation.Candidate.Directory.Inode || database.Allocation.DirectoryInode == r.physical.observation.Source.Directory.Inode {
		t.Fatal("archive used preserved allocation")
	}
	preparation, err := r.fx.s.ReadPreparationEvidence(t.Context(), next.DatabaseID)
	if err != nil || preparation.DirectoryInode != database.Allocation.DirectoryInode {
		t.Fatal("archive/preparation overlay diverged", err)
	}
	old, err := r.fx.s.ReadSQLitePreparedSource(t.Context(), r.fx.app, "main", r.manifest.Safety.PreparationID)
	if err != nil || old.Replica.EpochID != r.manifest.Facts.EpochID || old.Credential.EpochID != r.manifest.Facts.EpochID {
		t.Fatal("historical preparation followed current epoch", err)
	}
	scopes, err := r.fx.s.ReadCredentialScopes(t.Context(), r.fx.app)
	if err != nil || len(scopes) != 1 || scopes[0].Replica.EpochID != next.EpochID {
		t.Fatal("credential scope not current", err)
	}
	permits, err := r.fx.s.ReadWriterPermits(t.Context(), r.manifest.Facts.IncarnationID)
	if err != nil || len(permits) != 1 || !permits[0].AllowsReplica(next.BindingID, next.EpochID, next.ConfigSHA256) {
		t.Fatal("writer/replica reader", err)
	}
	if _, _, err = r.fx.s.RemovalCandidate(t.Context(), r.fx.app); err == nil {
		t.Fatal("multi-epoch removal restriction removed")
	}
	if err = r.fx.s.CheckReplicaDestinationOwner(t.Context(), next.Destination.Endpoint, next.Destination.Bucket, next.RemotePrefix, data.ReplicaBindingID(prepID("e"))); err == nil {
		t.Fatal("foreign owner accepted reserved epoch prefix")
	}
}
