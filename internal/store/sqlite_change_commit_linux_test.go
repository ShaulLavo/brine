//go:build linux

package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSQLiteChangeCommitRetainsExactSourceCapability(t *testing.T) {
	for _, guardRelease := range []bool{false, true} {
		t.Run(map[bool]string{false: "source", true: "guard"}[guardRelease], func(t *testing.T) { testChangeCommitExclusion(t, guardRelease) })
	}
}
func testChangeCommitExclusion(t *testing.T, guardRelease bool) {
	r := newChangeFixture(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(proceed) }) }
	t.Cleanup(unblock)
	var checks atomic.Int32
	r.physical.onCheck = func() {
		if checks.Add(1) == 2 {
			close(entered)
			<-proceed
		}
	}
	claimed := make(chan error, 1)
	go func() { _, err := r.journal.Claim(context.Background()); claimed <- err }()
	<-entered
	released, started := make(chan error, 1), make(chan struct{})
	var cleaned atomic.Bool
	go func() { close(started); released <- releaseChangeCommitSource(r, guardRelease, &cleaned) }()
	<-started
	select {
	case err := <-released:
		t.Fatal("release crossed in-flight commit", err)
	default:
	}
	if cleaned.Load() {
		t.Fatal("physical cleanup crossed commit")
	}
	unblock()
	if err := <-claimed; err != nil {
		t.Fatal("guard was not retained through commit", err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if _, err := r.fx.s.ReadSQLiteChangeAttempt(t.Context(), r.op.ID); err != nil {
		t.Fatal("claim not durable", err)
	}
}
func releaseChangeCommitSource(r *changeFixture, guardRelease bool, cleaned *atomic.Bool) error {
	if guardRelease {
		return r.physical.guard.Release()
	}
	return r.physical.hold.ReleaseSource(func() error { cleaned.Store(true); return nil })
}
