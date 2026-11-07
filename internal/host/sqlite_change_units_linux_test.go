//go:build linux

package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"github.com/ShaulLavo/brine/internal/store"
)

type sqliteChangeUnitRecorder struct {
	base    *sqlitePrepExecutor
	reloads int
}

func (r *sqliteChangeUnitRecorder) Execute(ctx context.Context, c localexec.Command) (localexec.Result, error) {
	if c.Path != "/usr/bin/systemctl" || len(c.Args) != 2 || c.Args[1] != "daemon-reload" {
		return r.base.Execute(ctx, c)
	}
	r.reloads++
	r.base.mu.Lock()
	r.base.calls = append(r.base.calls, c.Path+" "+strings.Join(c.Args, " "))
	r.base.mu.Unlock()
	return localexec.Result{}, ctx.Err()
}
func TestSQLiteChangeInstallsNewEpochUnitWithoutStarting(t *testing.T) {
	r, s, _ := sqliteChangeSourceRig(t)
	sqliteChangeMechanicsCandidate(t, s)
	for _, intent := range []sqliteswap.Stage{sqliteswap.PreserveIntent, sqliteswap.PromoteIntent} {
		if err := s.move(t.Context(), intent); err != nil {
			t.Fatal(err)
		}
	}
	next := s.units.before
	next.Binding.EpochID = strings.Repeat("9", 32)
	prefix, err := data.RemotePrefix(r.replica.Destination.BasePrefix, r.database.IncarnationID, r.database.DatabaseID, data.ReplicaEpochID(next.Binding.EpochID))
	if err != nil {
		t.Fatal(err)
	}
	next.Binding.Prefix = prefix
	next.Config, err = replication.RenderConfig(next.Binding)
	if err != nil {
		t.Fatal(err)
	}
	next.ConfigPath = filepath.Join(r.root, "replication", next.Binding.BindingID, "configs", strings.TrimPrefix(replication.ConfigHash(next.Config), "sha256:")+".yml")
	unit, err := quadlet.RenderReplica(quadlet.ReplicaUnitOptions{Binding: next.Binding, Config: next.Config, ConfigPath: next.ConfigPath, CredentialPath: filepath.Join(r.root, "credentials/s3/primary/v2.env"), LifetimeLock: next.LifetimeLock})
	if err != nil {
		t.Fatal(err)
	}
	next.Service = unit.Bytes()
	s.units.after = next
	s.units.publisher = replication.ArtifactPublisher{StateRoot: r.root, UnitRoot: filepath.Join(r.home, ".config/systemd/user")}
	recorder := &sqliteChangeUnitRecorder{base: r.exec}
	s.units.session, err = localexec.NewSession(recorder, uint32(os.Geteuid()), "/", time.Minute) //nolint:gosec // Test UID.
	if err != nil {
		t.Fatal(err)
	}
	if err = s.installUnits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.installUnits(t.Context()); err != nil {
		t.Fatal("adopted unit", err)
	}
	raw, err := os.ReadFile(next.ServicePath) //nolint:gosec // Exact rendered fixture unit.
	if err != nil || !strings.Contains(string(raw), next.Binding.EpochID) || strings.Contains(string(raw), s.units.before.Binding.EpochID) || recorder.reloads != 2 {
		t.Fatal("new epoch unit not installed", err, recorder.reloads)
	}
	r.exec.assertNothingStarted(t)
}
func TestSQLiteChangePrefixComparisonsDoNotGrantAuthority(t *testing.T) {
	r, s, _ := sqliteChangeSourceRig(t)
	if err := s.setPrefix(store.SQLiteChangePrefixObservation{}); err == nil {
		t.Fatal("empty prefix observation admitted")
	}
	if _, err := probeSQLiteChangePrefix(t.Context(), sqliteswap.Manifest{}, "", store.SQLiteEpochAccess{}, restore.Credentials{}); err == nil {
		t.Fatal("empty listing or association became authority")
	}
	r.exec.assertNothingStarted(t)
}
