//go:build linux

package store

import (
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/drop"
)

func TestDropVisitHistoricalClock(t *testing.T) {
	for _, ns := range []int64{-100, 0, 100} {
		t.Run(time.Unix(0, ns).Format(time.RFC3339Nano), func(t *testing.T) { testDropHistoricalVisit(t, ns) })
	}
}
func testDropHistoricalVisit(t *testing.T, ns int64) {
	t.Helper()
	f := newDropFixture(t)
	f.a.Now = time.Unix(0, -1000).UTC()
	p := f.prepared(t, "historical", "historical")
	seedLiveDrop(t, f, p)
	now := time.Unix(0, ns).UTC()
	if err := f.s.RenewDropVisit(t.Context(), p.Incarnation, 2, drop.Visit{Method: "GET", Path: "/", FetchMode: "navigate", FetchDest: "document", FetchSite: "none", Status: 200, Content: true, Authorized: true}, now); err != nil {
		t.Fatal(err)
	}
	d, err := f.s.ReadDropIncarnation(t.Context(), p.Incarnation)
	if err != nil || !d.Lifetime.LastVisit.Equal(now) {
		t.Fatal(d.Lifetime.LastVisit, err)
	}
}
