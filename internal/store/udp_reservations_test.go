//go:build linux

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/target"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// insertUDPFixture writes one staged reservation, and its app when missing, in
// one admitted write transaction. Racing callers then wait for the write lock
// like store writers do, so only the endpoint index can refuse one of them.
func insertUDPFixture(t *testing.T, s *Store, id, app, op string, port target.Port) error {
	t.Helper()
	tx, cancel, err := s.beginWrite(testHangCap(t))
	defer cancel()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var incarnation string
	err = tx.QueryRow("SELECT id FROM apps WHERE name=? AND retired_at IS NULL", app).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		incarnation, err = insertUDPFixtureApp(tx, app)
	}
	if err != nil {
		return err
	}
	r := plan.UDPReservation{ID: id, App: app, Incarnation: incarnation, State: "staged", Owner: op, Endpoint: plan.UDPEndpoint{Family: "ipv4", BindAddress: "192.0.2.10", HostPort: port}}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO udp_reservations(id,app,incarnation,family,bind_address,host_port,state,owner,created_by,canonical) VALUES(?,?,?,?,?,?,'staged',?,?,?)", id, app, r.Incarnation, r.Endpoint.Family, r.Endpoint.BindAddress, port, op, op, raw); err != nil {
		return err
	}
	return tx.Commit()
}

func insertUDPFixtureApp(tx *sql.Tx, app string) (string, error) {
	incarnation, err := data.NewID()
	if err != nil {
		return "", err
	}
	_, err = tx.Exec("INSERT INTO apps(id,name) VALUES(?,?)", incarnation, app)
	return incarnation, err
}
func TestUDPRealSQLiteReservationInvariants(t *testing.T) {
	s := openTest(t)
	op := operation(t, s)
	generation, err := s.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := insertUDPFixture(t, s, "udp-first", "hello", op, 4433); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE udp_reservations SET incarnation='different' WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='active' WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='released',owner=NULL WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='releasing',owner=NULL WHERE id='udp-first'",
	} {
		if _, err := s.db.Exec(query); err == nil {
			t.Fatalf("accepted illegal reservation mutation: %s", query)
		}
	}
	requireUniqueRefusal(t, insertUDPFixture(t, s, "udp-other", "other", op, 4433), udpEndpointColumns)
	requireUniqueRefusal(t, insertUDPFixture(t, s, "udp-extra", "hello", op, 4434), udpClaimColumns)
	for _, query := range []string{
		"UPDATE udp_reservations SET state='active',owner=NULL WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='releasing',owner='" + op + "' WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='active',owner=NULL WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='releasing',owner='" + op + "' WHERE id='udp-first'",
		"UPDATE udp_reservations SET state='released',owner=NULL,released_by='" + op + "' WHERE id='udp-first'",
	} {
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(query, err)
		}
	}
	if _, err := s.db.Exec("UPDATE udp_reservations SET state='active' WHERE id='udp-first'"); err == nil {
		t.Fatal("released row became active with released_by still set")
	}
	if err := insertUDPFixture(t, s, "udp-new", "other", op, 4433); err != nil {
		t.Fatal("released endpoint not reusable", err)
	}
	actual, err := s.Generation(t.Context())
	if err != nil || actual != generation {
		t.Fatal("reservations advanced control generation", actual, generation, err)
	}
	inventory, err := s.InventoryState(t.Context())
	if err != nil || len(inventory.UDPReservations) != 1 || inventory.UDPReservations[0].ID != "udp-new" {
		t.Fatal(inventory.UDPReservations, err)
	}
}
func TestUDPRealSQLiteEndpointRace(t *testing.T) {
	a := openTest(t)
	op := operation(t, a)
	b, err := OpenReadWrite(t.Context(), a.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i, s := range []*Store{a, b} {
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			results <- insertUDPFixture(t, s, []string{"udp-a", "udp-b"}[i], []string{"first", "second"}[i], op, 4433)
		}(i, s)
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
			continue
		}
		requireUniqueRefusal(t, err, udpEndpointColumns)
	}
	if wins != 1 {
		t.Fatal("endpoint race winners", wins)
	}
}

// Columns SQLite names when a partial unique index refuses a reservation.
const (
	udpEndpointColumns = "udp_reservations.bind_address, udp_reservations.host_port"
	udpClaimColumns    = "udp_reservations.app"
)

// requireUniqueRefusal accepts only the reservation insert being refused by the
// unique index over columns, so a setup failure cannot pass as a refusal.
func requireUniqueRefusal(t *testing.T, err error, columns string) {
	t.Helper()
	var refused *sqlite.Error
	if !errors.As(err, &refused) || refused.Code() != sqlite3.SQLITE_CONSTRAINT_UNIQUE || !strings.Contains(err.Error(), "UNIQUE constraint failed: "+columns+" (") {
		t.Fatalf("want a unique-index refusal on %s, got %v", columns, err)
	}
}
func TestUDPIncarnationFoundedKeptAndReadBack(t *testing.T) {
	s := openTest(t)
	id, in := saved(t, s)
	r := release(t, s, id)
	r.PlanID = id
	commitTestRelease(t, s, "hello", r, "first-release")
	before, err := s.LoadBrineState(t.Context(), in.Snapshot.Identity, 1)
	if err != nil || len(before.UDP.Incarnations) != 1 || !data.ValidID(before.UDP.Incarnations[0].ID) {
		t.Fatal(before.UDP, err)
	}
	commitTestRelease(t, s, "hello", r, "second-release")
	after, err := s.LoadBrineState(t.Context(), in.Snapshot.Identity, 2)
	if err != nil || after.UDP.Incarnations[0] != before.UDP.Incarnations[0] {
		t.Fatal(after.UDP, err)
	}
}
func TestUDPFoundingIdentityChangesOnlyAfterHeadRetirement(t *testing.T) {
	s := openTest(t)
	in := fixture(t)
	var first string
	for i, version := range []string{"first", "update", "recreated"} {
		in.Desired.Environment[0].Value = version
		in.State.Generation = uint64(i)
		in.Snapshot.Generation = target.Known(uint64(i))
		p, err := plan.Build(in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.SavePlan(t.Context(), p, in.Desired); err != nil {
			t.Fatal(err)
		}
		r := release(t, s, version)
		r.PlanID = p.Hash
		commitTestRelease(t, s, "hello", r, "version-"+version)
		var incarnation string
		if err = s.db.QueryRow("SELECT id FROM apps WHERE name='hello' AND retired_at IS NULL").Scan(&incarnation); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = incarnation
		}
		if i == 1 && incarnation != first {
			t.Fatal("update refounded identity")
		}
		if i == 2 && (incarnation == first || !data.ValidID(incarnation)) {
			t.Fatal("recreated app inherited old incarnation")
		}
		if i == 1 {
			if _, err = s.db.Exec("UPDATE apps SET retired_at=? WHERE name='hello' AND retired_at IS NULL", timestamp()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestUDPReservationPersistsAndDirectCommitCannotBypassGate(t *testing.T) {
	s := openTest(t)
	op := operation(t, s)
	if err := insertUDPFixture(t, s, "udp-persisted", "hello", op, 4433); err != nil {
		t.Fatal(err)
	}
	other, err := OpenReadOnly(t.Context(), s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	state, err := other.LoadBrineState(t.Context(), fixture(t).Snapshot.Identity, 0)
	if err != nil || len(state.UDP.Reservations) != 1 || state.UDP.Reservations[0].ID != "udp-persisted" {
		t.Fatal(state.UDP, err)
	}
	r := release(t, s, "forged-http-only-commit")
	commitOp, _, err := s.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: r.PlanID}, "udp-test", "forged-http-only-commit")
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]ops.State{{ops.Queued, ops.Preflight}, {ops.Preflight, ops.Preparing}, {ops.Preparing, ops.Committing}} {
		if err := s.TransitionOperation(t.Context(), commitOp.ID, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	r.ID = commitOp.ID
	if err := s.CommitRelease(t.Context(), "hello", r); !errors.Is(err, ErrConflict) {
		t.Fatal("HTTP-only commit abandoned a UDP reservation", err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM releases").Scan(&count); err != nil || count != 0 {
		t.Fatal("refused commit changed release history", count, err)
	}
}
