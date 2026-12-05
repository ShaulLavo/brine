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
