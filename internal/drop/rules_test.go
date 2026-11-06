package drop

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestIncarnationCanonicalBits(t *testing.T) {
	id, err := NewIncarnation(bytes.NewReader(make([]byte, 16)))
	if err != nil || string(id) != "d"+strings.Repeat("a", 26) {
		t.Fatalf("%s %v", id, err)
	}
	for _, raw := range []string{"", string(id) + "a", "D" + string(id)[1:], "d" + strings.Repeat("A", 26), "d" + strings.Repeat("a", 25) + "b", "d" + strings.Repeat("a", 24) + "/x", "d" + strings.Repeat("0", 26)} {
		if _, err := ParseIncarnation(raw); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	for _, tail := range []string{"a", "e", "i", "m", "q", "u", "y", "4"} {
		if _, err := ParseIncarnation("d" + strings.Repeat("a", 25) + tail); err != nil {
			t.Fatal(err)
		}
	}
	var id2 IncarnationID
	if err := json.Unmarshal([]byte(`"d`+strings.Repeat("a", 25)+`b"`), &id2); err == nil {
		t.Fatal("JSON bypass")
	}
}

func TestClosedStateTransitions(t *testing.T) {
	states := []State{Planned, Live, Disposing, Disposed, Abandoned, Suspended, State("forged")}
	allowed := map[[2]State]bool{{Planned, Live}: true, {Planned, Abandoned}: true, {Live, Disposing}: true, {Live, Suspended}: true, {Suspended, Disposing}: true, {Disposing, Disposed}: true}
	for _, from := range states {
		checkTransitions(t, from, states, allowed)
	}
	if CanPublish(Disposed, Private, Public) || CanPublish(Live, Public, Private) || !CanPublish(Live, Private, Public) {
		t.Fatal("visibility transition")
	}
}

func checkTransitions(t *testing.T, from State, states []State, allowed map[[2]State]bool) {
	t.Helper()
	for _, to := range states {
		if CanTransition(from, to) != allowed[[2]State{from, to}] {
			t.Fatalf("%s -> %s", from, to)
		}
	}
}

func lifetimeFixture() LifetimeState {
	created := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	return LifetimeState{Lifetime: Lifetime{CreatedAt: created, WindowStart: created}, State: Live, TTL: 24 * time.Hour}
}

func TestLifetimeBoundariesAndNoResurrection(t *testing.T) {
	s := lifetimeFixture()
	deadline, ok := s.Deadline()
	if !ok || !deadline.Equal(s.Lifetime.CreatedAt.Add(s.TTL)) {
		t.Fatal("creation deadline")
	}
	before := func() time.Time { return deadline.Add(-time.Nanosecond) }
	exact := func() time.Time { return deadline }
	if !s.Admitted(before) || s.Admitted(exact) {
		t.Fatal("exact deadline")
	}
	if _, err := s.Keep(exact); err == nil {
		t.Fatal("keep resurrected expired")
	}
	if _, err := s.Expire(exact); err == nil {
		t.Fatal("expire resurrected expired")
	}
	if _, err := s.Renew(qualifyingVisit(), exact); err == nil {
		t.Fatal("visit resurrected expired")
	}
	disposed, err := s.BeginTTLDisposal(exact)
	if err != nil || disposed.State != Disposing {
		t.Fatal("expiry disposal", err)
	}
	if _, err := s.BeginTTLDisposal(before); err == nil {
		t.Fatal("early disposal")
	}
	if _, err := disposed.Keep(before); err == nil {
		t.Fatal("disposing keep")
	}
	pinned, err := s.Keep(before)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pinned.Deadline(); ok || !pinned.Admitted(exact) {
		t.Fatal("pinned deadline")
	}
	later := func() time.Time { return deadline.Add(48 * time.Hour) }
	unpinned, err := pinned.Expire(later)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := unpinned.Deadline()
	if !ok || !d.Equal(later().Add(s.TTL)) || unpinned.Lifetime.Pinned {
		t.Fatal("fresh unpin window")
	}
}

func TestLifetimeMaxAndVisitDisposalOrdering(t *testing.T) {
	s := lifetimeFixture()
	s.Lifetime.WindowStart = s.Lifetime.CreatedAt.Add(time.Hour)
	s.LastVisit = s.Lifetime.CreatedAt.Add(2 * time.Hour)
	d, _ := s.Deadline()
	if !d.Equal(s.LastVisit.Add(s.TTL)) {
		t.Fatal("max visit")
	}
	s.LastVisit = s.Lifetime.CreatedAt.Add(-time.Hour)
	d, _ = s.Deadline()
	if !d.Equal(s.Lifetime.WindowStart.Add(s.TTL)) {
		t.Fatal("max window")
	}
	old, _ := s.Deadline()
	renewed, err := s.Renew(qualifyingVisit(), func() time.Time { return old.Add(-time.Nanosecond) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renewed.BeginTTLDisposal(func() time.Time { return old }); err == nil {
		t.Fatal("stale sweep beat committed visit")
	}
	for _, state := range []State{Planned, Disposing, Disposed, Abandoned, Suspended} {
		s.State = state
		if s.Admitted(func() time.Time { return s.Lifetime.CreatedAt }) {
			t.Fatalf("admitted %s", state)
		}
	}
}

func qualifyingVisit() Visit {
	return Visit{Method: "GET", Path: "/index.html", Content: true, Authorized: true, Status: 200, FetchMode: "navigate", FetchDest: "document", FetchSite: "none", UserAgent: "Mozilla/5.0"}
}

func TestVisitClassification(t *testing.T) {
	good := qualifyingVisit()
	if !good.Qualifies() {
		t.Fatal("navigation")
	}
	cases := []Visit{good, good, good, good, good, good, good, good, good, good, good, good, good, good, good, good, good, good, good}
	cases[0].Method = "HEAD"
	cases[1].Purpose = "prefetch"
	cases[2].SecPurpose = "prefetch;prerender"
	cases[3].FetchMode = ""
	cases[4].FetchDest = ""
	cases[5].FetchSite = ""
	cases[6].UserAgent = "Googlebot/2.1"
	cases[7].Authorized = false
	cases[8].Path = "/.brine/status"
	cases[9].Status = 302
	cases[10].Status = 500
	cases[11].Upgrade = true
	cases[12].FailedColdStart = true
	cases[13].HeadersFlushed = true
	cases[14].FetchDest = "empty"
	cases[15].FetchMode = "cors"
	cases[16].Method = "POST"
	cases[17].Purpose = "PrErEnDeR"
	cases[18].Path = "/.brine"
	for i, v := range cases {
		if v.Qualifies() {
			t.Fatalf("case %d renewed", i)
		}
	}
	for _, status := range []int{200, 204, 206, 299} {
		good.Status = status
		if !good.Qualifies() {
			t.Fatalf("2xx %d", status)
		}
	}
}
