//go:build linux

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func TestResolutionFencesActiveAndSuccessfulDescendantsAcrossAncestry(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "succeeded"}[settled], func(t *testing.T) {
			assertResolutionAncestryFence(t, settled)
		})
	}
}

func assertResolutionAncestryFence(t *testing.T, settled bool) {
	t.Helper()
	s := openTest(t)
	ctx := context.Background()
	root, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "root")
	if err != nil {
		t.Fatal(err)
	}
	advanceAncestryStates(t, s, ctx, root.ID, ops.Preparing, ops.RecoveryRequired)
	makeChild := func(source, key string) Operation {
		op, _, e := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, App: "hello", SecretRef: "token", RecoveryOf: source}, "fixture", key)
		if e != nil {
			t.Fatal(e)
		}
		return op
	}
	middle := makeChild(root.ID, "middle")
	advanceAncestryStates(t, s, ctx, middle.ID, ops.Preflight, ops.RecoveryRequired)
	descendant := makeChild(middle.ID, "descendant")
	if settled {
		advanceAncestryStates(t, s, ctx, descendant.ID, ops.Preflight, ops.Succeeded)
	}
	if _, _, err = s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, App: "hello", SecretRef: "token", RecoveryOf: root.ID}, "fixture", "old-source-again"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ancestor accepted despite descendant: %v", err)
	}
}

func advanceAncestryStates(t *testing.T, s *Store, ctx context.Context, id string, states ...ops.State) {
	t.Helper()
	for _, state := range states {
		if err := s.SetOperationState(ctx, id, state); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNewestResolutionFollowsTheSourceFamily(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	root, _, err := s.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "root")
	if err != nil {
		t.Fatal(err)
	}
	advanceAncestryStates(t, s, ctx, root.ID, ops.Preparing, ops.RecoveryRequired)
	newest := func(id string) *ops.Resolution {
		t.Helper()
		r, e := s.NewestResolution(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	if r := newest(root.ID); r != nil {
		t.Fatal("unresolved source reported a resolution", r)
	}
	resolve := func(source, key string, states ...ops.State) Operation {
		op, _, e := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, App: "hello", SecretRef: "token", RecoveryOf: source}, "fixture", key)
		if e != nil {
			t.Fatal(e)
		}
		advanceAncestryStates(t, s, ctx, op.ID, states...)
		return op
	}
	failed := resolve(root.ID, "failed", ops.Preflight, ops.Failed)
	if r := newest(root.ID); r == nil || *r != (ops.Resolution{ID: failed.ID, State: ops.Failed}) {
		t.Fatal(r)
	}
	middle := resolve(root.ID, "middle", ops.Preflight, ops.RecoveryRequired)
	settled := resolve(middle.ID, "settled", ops.Preflight, ops.Succeeded)
	want := ops.Resolution{ID: settled.ID, State: ops.Succeeded}
	for _, id := range []string{root.ID, middle.ID} {
		if r := newest(id); r == nil || *r != want {
			t.Fatal(id, r)
		}
	}
	if r := newest(settled.ID); r != nil {
		t.Fatal("resolution reported itself", r)
	}
}

func TestNewestResolutionReadsTheWholeFamily(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	root := operation(t, s)
	advanceAncestryStates(t, s, ctx, root, ops.Preflight, ops.RecoveryRequired)
	source, err := s.GetOperation(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(of, key string, states ...ops.State) Operation {
		op, _, e := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: source.PlanID, RecoveryOf: of}, "fixture", key)
		if e != nil {
			t.Fatal(e)
		}
		advanceAncestryStates(t, s, ctx, op.ID, states...)
		return op
	}
	newest := func(id string) *ops.Resolution {
		t.Helper()
		r, e := s.NewestResolution(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	failed := resolve(root, "failed", ops.Preflight, ops.Failed)
	a := resolve(root, "a", ops.Preflight, ops.RecoveryRequired)
	if r := newest(a.ID); r != nil {
		t.Fatal("the family winner reported another receipt", r)
	}
	if r := newest(root); r == nil || *r != (ops.Resolution{ID: a.ID, State: ops.RecoveryRequired}) {
		t.Fatal("root does not name the winner", r, failed.ID)
	}
	b := resolve(root, "b", ops.Preflight, ops.Preparing, ops.RollingBack, ops.RolledBack)
	// A backwards clock must not hide the settled receipt behind an older failure.
	if _, err = s.db.ExecContext(ctx, "UPDATE operations SET created_at='2000-01-01T00:00:00Z' WHERE id=?", b.ID); err != nil {
		t.Fatal(err)
	}
	want := ops.Resolution{ID: b.ID, State: ops.RolledBack}
	for _, id := range []string{root, a.ID} {
		if r := newest(id); r == nil || *r != want {
			t.Fatal("sibling settlement not reported for", id, r)
		}
	}
}

func TestNewestResolutionSiblingsAgreeOnOneWinner(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	root := operation(t, s)
	advanceAncestryStates(t, s, ctx, root, ops.Preflight, ops.RecoveryRequired)
	source, err := s.GetOperation(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(key string) Operation {
		op, _, e := s.CreateOperation(ctx, ops.Intent{Kind: ops.Resolve, PlanID: source.PlanID, RecoveryOf: root}, "fixture", key)
		if e != nil {
			t.Fatal(e)
		}
		advanceAncestryStates(t, s, ctx, op.ID, ops.Preflight, ops.RecoveryRequired)
		return op
	}
	a := resolve("a")
	b := resolve("b")
	got := map[string]*ops.Resolution{}
	for _, id := range []string{a.ID, b.ID} {
		r, e := s.NewestResolution(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		got[id] = r
	}
	if got[b.ID] != nil {
		t.Fatal("winner B points elsewhere", got[b.ID])
	}
	if got[a.ID] == nil || *got[a.ID] != (ops.Resolution{ID: b.ID, State: ops.RecoveryRequired}) {
		t.Fatal("A does not point to winner B", got[a.ID])
	}
}
