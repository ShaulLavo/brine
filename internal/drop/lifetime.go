package drop

import (
	"errors"
	"time"
)

var ErrLifetime = errors.New("drop lifetime not admitted")

// Clock is injected. Domain rules never read a wall clock themselves.
type Clock func() time.Time

// Lifetime is the manifest projection, not an independent expiry authority.
type Lifetime struct {
	CreatedAt   time.Time `json:"created_at"`
	WindowStart time.Time `json:"window_start"`
	Pinned      bool      `json:"pinned"`
}

// LifetimeState is a snapshot of ONE authoritative incarnation transaction.
// Pure returned values must be committed with that transaction's version check.
// A manifest and gateway session database cannot supply LastVisit or TTL.
type LifetimeState struct {
	Lifetime  Lifetime
	State     State
	LastVisit time.Time
	TTL       time.Duration
}

func (l Lifetime) valid() bool { return validRecordTime(l.CreatedAt) && validRecordTime(l.WindowStart) }

func validRecordTime(value time.Time) bool {
	_, offset := value.Zone()
	return !value.IsZero() && value.Year() >= 0 && value.Year() <= 9999 && offset > -24*60*60 && offset < 24*60*60 && offset%60 == 0
}

func (s LifetimeState) valid() bool { return s.Lifetime.valid() && s.State.Valid() && s.TTL > 0 }

// Deadline uses the maximum even after a backwards clock step. False means no
// deadline; callers must use Admitted, which also refuses an invalid snapshot.
func (s LifetimeState) Deadline() (time.Time, bool) {
	if !s.valid() || s.Lifetime.Pinned {
		return time.Time{}, false
	}
	base := s.Lifetime.CreatedAt
	if s.Lifetime.WindowStart.After(base) {
		base = s.Lifetime.WindowStart
	}
	if s.LastVisit.After(base) {
		base = s.LastVisit
	}
	return base.Add(s.TTL), true
}

func (s LifetimeState) admittedAt(now time.Time) bool {
	if !s.valid() || s.State != Live || now.IsZero() {
		return false
	}
	deadline, has := s.Deadline()
	return !has || now.Before(deadline)
}

func (s LifetimeState) Admitted(clock Clock) bool { return s.admittedAt(clock()) }

func (s LifetimeState) Keep(clock Clock) (LifetimeState, error) {
	if !s.Admitted(clock) {
		return LifetimeState{}, ErrLifetime
	}
	s.Lifetime.Pinned = true
	return s, nil
}

// Expire unpins and starts a fresh policy window; it does not dispose immediately.
func (s LifetimeState) Expire(clock Clock) (LifetimeState, error) {
	now := clock()
	if !s.admittedAt(now) {
		return LifetimeState{}, ErrLifetime
	}
	s.Lifetime.Pinned = false
	s.Lifetime.WindowStart = now
	return s, nil
}

// Renew applies the pre-flush qualifying visit only while still admitted. Body
// completion and stale sweeper observations cannot authorize renewal or disposal.
func (s LifetimeState) Renew(visit Visit, clock Clock) (LifetimeState, error) {
	now := clock()
	if !visit.Qualifies() || !s.admittedAt(now) {
		return LifetimeState{}, ErrLifetime
	}
	if now.After(s.LastVisit) {
		s.LastVisit = now
	}
	return s, nil
}

func (s LifetimeState) BeginTTLDisposal(clock Clock) (LifetimeState, error) {
	deadline, has := s.Deadline()
	now := clock()
	if !has || s.State != Live || now.IsZero() || now.Before(deadline) {
		return LifetimeState{}, ErrLifetime
	}
	s.State = Disposing
	return s, nil
}
