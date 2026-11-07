//go:build linux

package store

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

func TestSQLiteChangeLargeReviewBoundedClaim(t *testing.T) {
	r := newChangeFixture(t)
	var raw []byte
	if err := r.fx.s.db.QueryRowContext(t.Context(), "SELECT canonical FROM data_sqlite_change_reviews WHERE id=?", r.manifest.Review.SHA256).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	review, err := sqliteswap.DecodeReview(raw)
	if err != nil {
		t.Fatal(err)
	}
	review.Artifact = append(bytes.Repeat([]byte("-- bounded reviewed artifact padding\n"), 3000), review.Artifact...)
	encoded, err := sqliteswap.EncodeReview(review)
	if err != nil || len(encoded) <= sqliteswap.ManifestLimit {
		t.Fatal("large review control", err)
	}
	r.manifest.Review = sqliteswap.ReviewRef{SHA256: sqliteHash(encoded), Size: len(encoded)}
	if err = r.cap.Close(); err != nil {
		t.Fatal(err)
	}
	if err = r.physical.guard.Release(); err != nil {
		t.Fatal(err)
	}
	r.planID, err = r.fx.s.SaveSQLiteChangePlan(t.Context(), r.manifest, review)
	if err != nil {
		t.Fatal(err)
	}
	r.op = r.operation(ops.SQLiteMigrate, "", "")
	r.bind(r.op)
	_, access := r.deliver()
	destination := r.fx.reserved.Replica.Destination
	r.physical.observation.NewPrefix = &SQLiteChangePrefixObservation{EpochID: r.manifest.NewEpoch, Endpoint: destination.Endpoint, Bucket: destination.Bucket, Prefix: r.manifest.NewPrefix, AccessID: access, Probe: restore.RemoteProbe{State: restore.RemoteEmpty, ObservedAt: r.fx.s.changeNow()}}
	collected := []byte{}
	for offset := 0; offset < len(encoded); offset += sqliteswap.ReviewChunkLimit {
		chunk, err := r.fx.s.ReadSQLiteChangeReview(t.Context(), r.planID, prepRequester, offset, sqliteswap.ReviewChunkLimit)
		if err != nil || len(chunk) > sqliteswap.ReviewChunkLimit {
			t.Fatal("bounded chunk", err)
		}
		collected = append(collected, chunk...)
	}
	if !bytes.Equal(collected, encoded) || sqliteHash(collected) != r.manifest.Review.SHA256 {
		t.Fatal("incomplete review")
	}
	if _, err = r.journal.Claim(t.Context()); err != nil {
		t.Fatal("large reviewed claim", err)
	}
	if _, err = r.fx.s.ReadSQLiteChangeReview(t.Context(), r.planID, prepRequester, 0, sqliteswap.ReviewChunkLimit+1); err == nil {
		t.Fatal("unbounded read accepted")
	}
	if _, err = r.fx.s.db.ExecContext(t.Context(), "UPDATE data_sqlite_change_reviews SET canonical=canonical WHERE id=?", r.manifest.Review.SHA256); err == nil {
		t.Fatal("immutable review updated")
	}
	if _, err = r.fx.s.db.ExecContext(t.Context(), "DELETE FROM data_sqlite_change_plans WHERE id=?", r.planID); err == nil {
		t.Fatal("immutable manifest deleted")
	}
}
