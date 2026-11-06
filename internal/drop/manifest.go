package drop

import (
	"encoding/json"
	"time"
)

const MaxManifestBytes = 2 << 20
const ManifestSchemaVersion = 1

type Manifest struct {
	SchemaVersion int     `json:"schema_version"`
	Generation    uint64  `json:"generation"`
	Zone          string  `json:"zone"`
	Entries       []Entry `json:"entries"`
}

type Entry struct {
	Name        Name          `json:"name"`
	Incarnation IncarnationID `json:"incarnation"`
	Kind        Kind          `json:"kind"`
	Visibility  Visibility    `json:"visibility"`
	SPA         bool          `json:"spa"`
	Lifetime    Lifetime      `json:"lifetime"`
	Grants      []Grant       `json:"grants"`
	OwnerGrants []Grant       `json:"owner_grants"`
}

type Grant struct {
	ID          GrantID   `json:"id"`
	TokenSHA256 string    `json:"token_sha256"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type manifestWire Manifest

func (m Manifest) valid(maxLive int) bool {
	if m.SchemaVersion != ManifestSchemaVersion || m.Generation == 0 || m.Entries == nil || len(m.Entries) > maxLive {
		return false
	}
	ns, err := NewNamespace(m.Zone, nil)
	if err != nil {
		return false
	}
	identities := make(map[IncarnationID]bool, len(m.Entries))
	grants := map[GrantID]bool{}
	hashes := map[string]bool{}
	previous := Name("")
	for _, entry := range m.Entries {
		if entry.Name <= previous || identities[entry.Incarnation] || !entry.valid(ns) {
			return false
		}
		if !uniqueGrants(entry.Grants, grants, hashes) || !uniqueGrants(entry.OwnerGrants, grants, hashes) {
			return false
		}
		previous = entry.Name
		identities[entry.Incarnation] = true
	}
	return true
}

func uniqueGrants(list []Grant, ids map[GrantID]bool, hashes map[string]bool) bool {
	for _, grant := range list {
		if !grant.valid() || ids[grant.ID] || hashes[grant.TokenSHA256] {
			return false
		}
		ids[grant.ID] = true
		hashes[grant.TokenSHA256] = true
	}
	return true
}

func (e Entry) valid(ns Namespace) bool {
	class, name := ns.Classify(string(e.Name) + "." + ns.Zone())
	return class == DropHost && name == e.Name && identityPair(e.Name, e.Incarnation) && e.Kind == Static && e.Visibility.valid() && e.Lifetime.valid() && e.Grants != nil && e.OwnerGrants != nil
}

func (g Grant) valid() bool {
	return validRandomID(string(g.ID), 'g') && digestValid(g.TokenSHA256) && validRecordTime(g.ExpiresAt)
}

func (m Manifest) MarshalJSON() ([]byte, error) {
	if !m.valid(len(m.Entries)) {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(manifestWire(m))
	if err != nil || len(raw) > MaxManifestBytes {
		return nil, ErrRecord
	}
	return raw, nil
}

func DecodeManifest(raw []byte, maxLive int) (Manifest, error) {
	value, err := decodeRecord[manifestWire](raw, MaxManifestBytes, []string{"schema_version", "generation", "zone", "entries"}, nil)
	if err != nil || !Manifest(value).valid(maxLive) {
		return Manifest{}, ErrRecord
	}
	return Manifest(value), nil
}

func (m *Manifest) UnmarshalJSON(raw []byte) error {
	// Byte bounds apply even without a policy. Serving callers additionally pass
	// the current policy max_live to DecodeManifest and join authoritative state.
	value, err := DecodeManifest(raw, MaxManifestBytes)
	if err == nil {
		*m = value
	}
	return err
}

func (e *Entry) UnmarshalJSON(raw []byte) error {
	type wire Entry
	value, err := decodeRecord[wire](raw, MaxManifestBytes, []string{"name", "incarnation", "kind", "visibility", "spa", "lifetime", "grants", "owner_grants"}, nil)
	if err == nil {
		*e = Entry(value)
	}
	return err
}

func (g *Grant) UnmarshalJSON(raw []byte) error {
	type wire Grant
	value, err := decodeRecord[wire](raw, MaxManifestBytes, []string{"id", "token_sha256", "expires_at"}, nil)
	if err != nil || !Grant(value).valid() {
		return ErrRecord
	}
	*g = Grant(value)
	return nil
}

func (l *Lifetime) UnmarshalJSON(raw []byte) error {
	type wire Lifetime
	value, err := decodeRecord[wire](raw, MaxManifestBytes, []string{"created_at", "window_start", "pinned"}, nil)
	if err != nil || !Lifetime(value).valid() {
		return ErrRecord
	}
	*l = Lifetime(value)
	return nil
}
