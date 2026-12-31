package policy

import (
	"bytes"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/spec"
)

// Two policies that differ in everything a policy contributes to a normalized app.
const (
	contributionsBefore = `
[[backup_destinations]]
reference="primary"
endpoint="https://storage.example"
region="region-1"
bucket="backups"
base_prefix="brine"
credential_ref="primary"
[[backup_retention]]
destination="primary"
endpoint="https://storage.example"
bucket="backups"
base_prefix="brine"
verification_id="11111111111111111111111111111111"
verified_at="2026-10-10T12:00:00Z"
freshness_seconds=3600
no_object_expiration=true
[[udp_grants]]
app="hello"
exposure="public"
bind_address="192.0.2.10"
client_address="relay.example.test"
host_ports={ min=4433, max=4435 }
`
	contributionsAfter = `
[backup]
min_sync_interval="20s"
max_sync_interval="30m"
snapshot_interval="12h"
min_snapshot_interval="2h"
max_snapshot_interval="18h"
[[backup_destinations]]
reference="primary"
endpoint="https://moved.example"
region="region-2"
bucket="moved"
base_prefix="brine"
credential_ref="primary"
[[udp_grants]]
app="hello"
exposure="public"
bind_address="192.0.2.11"
client_address="moved.example.test"
host_ports={ min=5433, max=5435 }
`
)

func TestUnderPolicyOfComparesOnlyTheAppInput(t *testing.T) {
	normalize := func(raw []byte, a spec.App) Desired {
		t.Helper()
		p, err := Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		d, err := Normalize(a, p)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	canonical := func(d Desired) []byte {
		t.Helper()
		raw, err := d.CanonicalBytes()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := append(fixture(t), []byte(contributionsBefore)...)
	after := append([]byte("minimum_free_disk_bytes = 1073741824\n"), fixture(t)...)
	after = bytes.Replace(after, []byte("# ports"), []byte("[app_ports]\nmin=21000\nmax=22000"), 1)
	after = bytes.Replace(after, []byte("memory_mb = 512"), []byte("memory_mb = 256"), 1)
	after = bytes.Replace(after, []byte("/srv/brine/data"), []byte("/srv/brine/moved"), 1)
	after = append(after, []byte(contributionsAfter)...)

	a := app(t)
	a.UDP = &spec.UDP{ContainerPort: 4433, Exposure: "public"}
	a.Runtime = &data.RuntimeIdentity{UID: 10001, GID: 10001}
	a.Databases = []data.SQLiteDatabase{{Name: "main", PersistentRoot: "/srv/brine/data", MountPath: "/data", Filename: "app.db", BackupDestination: "primary"}}
	recorded, current := normalize(before, a), normalize(after, a)
	unchanged := canonical(recorded)
	if bytes.Equal(unchanged, canonical(current)) {
		t.Fatal("fixture policies contribute the same values")
	}
	if !bytes.Equal(canonical(recorded.UnderPolicyOf(current, a)), canonical(current)) {
		t.Errorf("same app input differs:\n%s\n%s", canonical(recorded.UnderPolicyOf(current, a)), canonical(current))
	}
	if !bytes.Equal(canonical(recorded), unchanged) {
		t.Error("comparison changed the recorded input")
	}

	for name, edit := range map[string]func(*spec.App){
		"container_port": func(a *spec.App) { a.ContainerPort++ },
		"environment":    func(a *spec.App) { a.Environment = map[string]string{"MODE": "changed"} },
		"database":       func(a *spec.App) { a.Databases[0].Filename = "changed.db" },
		"udp_port":       func(a *spec.App) { a.UDP.ContainerPort++ },
		"resources":      func(a *spec.App) { a.Resources = &spec.Resources{MemoryMB: 128, PIDsLimit: 64} },
	} {
		changed := recorded.App()
		changed.Resources = nil
		edit(&changed)
		next := normalize(after, changed)
		if bytes.Equal(canonical(recorded.UnderPolicyOf(next, changed)), canonical(next)) {
			t.Errorf("%s: a different app input compares equal", name)
		}
	}
}
