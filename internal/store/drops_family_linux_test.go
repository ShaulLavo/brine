//go:build linux

package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ShaulLavo/brine/internal/drop"
)

// Real SQLite connections race metadata admission; gateway/live rows are
// pre-created fixture metadata, not evidence of a serving process.
func TestDropIncarnationAdmitsOneUnsettledFamilyAcrossConnections(t *testing.T) {
	f := newDropFixture(t)
	prepared := f.prepared(t, "family", "upload")
	seedLiveDrop(t, f, prepared)
	first := f.apply(t, f.plan(t, drop.Keep, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{}))
	second := f.apply(t, f.plan(t, drop.Expire, prepared.Name, prepared.Incarnation, 2, drop.ActionPayload{}))
	other, err := Open(f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	start, results := make(chan struct{}), make(chan error, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	go admitDropFamily(t.Context(), &workers, start, results, f.s, first.ID, f)
	go admitDropFamily(t.Context(), &workers, start, results, other, second.ID, f)
	close(start)
	workers.Wait()
	close(results)
	winners, refused := 0, 0
	for err := range results {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		refused++
	}
	if winners != 1 || refused != 1 {
		t.Fatalf("family race admitted %d and refused %d", winners, refused)
	}
}

func admitDropFamily(ctx context.Context, workers *sync.WaitGroup, start <-chan struct{}, result chan<- error, state *Store, operation string, f dropFixture) {
	defer workers.Done()
	<-start
	_, err := state.AdmitDropPlan(ctx, operation, f.a)
	result <- err
}
