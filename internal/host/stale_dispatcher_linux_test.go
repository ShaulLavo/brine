//go:build linux

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

// A dispatcher of build A can pass the source check, stall, and reach the
// lease only after the updater renamed build B over the installed path and
// reopened admission. It must not touch B's store.
func TestDispatcherThatOutlivedAnUpgradeRefusesUnderTheLease(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	swap := installStaleBinary(t)

	state, err := openState(t.Context(), dir, stateMutating)
	if err != nil {
		t.Fatal("build A while installed:", err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	swap()
	for _, mode := range []stateMode{stateMutating, stateReadOnly, stateSnapshot, statePreview} {
		state, err := openState(t.Context(), dir, mode)
		if state != nil || result.Classify(err).Code() != result.HostVersionMismatch {
			t.Fatalf("mode %d after the swap: %v %v", mode, state, err)
		}
		assertGateLock(t, false)
	}
	if _, err := readControlInventory(t.Context(), dir); result.Classify(err).Code() != result.HostVersionMismatch {
		t.Fatal("inventory after the swap:", err)
	}
	assertGateLock(t, false)
}

// Once the installed binary changes under a stalled dispatcher, every
// production dispatch path must preserve host_version_mismatch in its response
// envelope instead of dropping it or wrapping it as dependency_missing.
func TestStaleDispatcherReturnsHostVersionMismatchThroughProductionDispatch(t *testing.T) {
	gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	swap := installStaleBinary(t)
	swap()

	factory := staleDispatchFactory(t, dir)
	source := "fixture+1111111111111111111111111111111111111111"
	planArgs, err := json.Marshal(dispatch.PlanArgs{
		Spec:            "schema_version = 1\nname = \"demo\"\nimage = \"ghcr.io/example/demo@sha256:" + strings.Repeat("a", 64) + "\"\ncontainer_port = 8080\ndomains = [\"demo.example.com\"]\n",
		SchemaArtifacts: []data.SchemaArtifact{},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		op   string
		args json.RawMessage
	}{
		{"inventory", json.RawMessage(`{}`)},
		{"diagnose", json.RawMessage(`{"app":""}`)},
		{"logs", json.RawMessage(`{"app":"demo","tail":10}`)},
		{"readiness", json.RawMessage(`{}`)},
		{"sqlite_backup_status", json.RawMessage(`{"app":"demo","database":""}`)},
		{"status", json.RawMessage(`{"app":""}`)},
		{"plan", planArgs},
		{"apply", json.RawMessage(`{"plan_id":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","idempotency_key":"idem-0123456789abcdef"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			assertStaleDispatchRefusal(t, factory, source, tc.op, tc.args)
		})
	}
}

// Diagnose acquires a separate admission lease for each store read. Swapping
// the installed binary between the host-wide read and a per-app read must still
// fail the dispatch with host_version_mismatch rather than returning ok:true
// with unknown per-app facts.
func TestDiagnoseMidRequestBinarySwapReturnsHostVersionMismatch(t *testing.T) {
	for _, swapAfterOpens := range []int32{1, 2, 3, 4} {
		t.Run("after_store_open_"+string(rune('0'+swapAfterOpens)), func(t *testing.T) {
			assertDiagnoseMidSwap(t, swapAfterOpens)
		})
	}
}

func assertDiagnoseMidSwap(t *testing.T, swapAfterOpens int32) {
	t.Helper()
	gateDirectory(t)
	dir := gateStateDir(t)
	if err := store.Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	swap := installStaleBinary(t)
	var opens atomic.Int32
	reader := diagnose.Reader{
		Inventory: readOnlyInventoryCollector(dir, &inventory.Collector{
			FS:          staleInventoryFS{},
			Runner:      staleInventoryRunner{},
			IdentityKey: []byte("fixture-identity-key"),
		}),
		Store: diagnose.DiskStore{Open: func(ctx context.Context) (diagnose.OpenedStore, error) {
			if opens.Add(1) > swapAfterOpens {
				swap()
			}
			return openPassiveState(ctx, dir)
		}},
	}
	source := "fixture+1111111111111111111111111111111111111111"
	wire, err := dispatch.EncodeRequest(dispatch.Request{
		SchemaVersion: dispatch.SchemaVersion,
		Op:            "diagnose",
		RequestID:     "mid-swap-diagnose",
		Source:        source,
		Args:          json.RawMessage(`{"app":"demo"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := dispatch.NewServer("fixture", nil)
	server.Binding = &dispatch.Binding{Source: &source}
	server.Diagnose = reader
	envelope, err := server.Handle(t.Context(), bytes.NewReader(wire))
	if err == nil || envelope.OK || envelope.Error == nil || envelope.Error.Code != result.HostVersionMismatch {
		t.Fatalf("swapAfter=%d opens=%d envelope=%+v err=%v", swapAfterOpens, opens.Load(), envelope, err)
	}
	assertGateLock(t, false)
}

func assertStaleDispatchRefusal(t *testing.T, factory *ServerFactory, source, op string, args json.RawMessage) {
	t.Helper()
	wire, err := dispatch.EncodeRequest(dispatch.Request{
		SchemaVersion: dispatch.SchemaVersion,
		Op:            op,
		RequestID:     "stale-" + op,
		Source:        source,
		Args:          args,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := dispatch.NewServer("fixture", nil)
	server.Binding = &dispatch.Binding{Source: &source}
	server.Factory = factory.Build
	envelope, err := server.Handle(t.Context(), bytes.NewReader(wire))
	if err == nil || envelope.OK || envelope.Error == nil || envelope.Error.Code != result.HostVersionMismatch {
		t.Fatalf("%s envelope=%+v err=%v", op, envelope, err)
	}
	assertGateLock(t, false)
}

func staleDispatchFactory(t *testing.T, stateDir string) *ServerFactory {
	t.Helper()
	runner := enrolledRunner{uid: 1000, home: t.TempDir(), stateDir: stateDir}
	collector := func(context.Context) (dispatch.Inventory, error) {
		return &inventory.Collector{
			FS:          staleInventoryFS{},
			Runner:      staleInventoryRunner{},
			IdentityKey: []byte("fixture-identity-key"),
		}, nil
	}
	return &ServerFactory{
		version:       "fixture",
		authenticated: "deploy",
		openReadOnly: func(ctx context.Context, op, auth string) (*Runtime, error) {
			return composeReadOnlyRuntime(ctx, op, readOnlyDeps{
				runner:        runner,
				authenticated: auth,
				loader:        DiskPolicy{},
				loadKey:       func(context.Context) ([]byte, error) { return []byte("fixture-identity-key"), nil },
				loadRequester: func(context.Context, string) (string, error) { return "deploy", nil },
				execRunner:    localexec.ExecRunner{},
			})
		},
		openMetadataPlan: func(ctx context.Context, _ string, auth string) (*Runtime, error) {
			return composeMetadataPlanRuntime(ctx, runner, auth)
		},
		openMetadataSubmit: func(ctx context.Context, op, auth string) (*Runtime, error) {
			return composeMetadataSubmitRuntime(ctx, op, metadataSubmitDeps{
				runner:        runner,
				authenticated: auth,
				loader:        DiskPolicy{},
				loadKey:       func(context.Context) ([]byte, error) { return []byte("fixture-identity-key"), nil },
				loadRequester: func(context.Context, string) (string, error) { return "deploy", nil },
				execRunner:    localexec.ExecRunner{},
			})
		},
		inventory:          collector,
		readinessInventory: collector,
		diagnosticStateDir: stateDir,
	}
}

func installStaleBinary(t *testing.T) func() {
	t.Helper()
	bin := t.TempDir()
	running := filepath.Join(bin, "brine.a")
	installed := filepath.Join(bin, "brine")
	writeExecutable(t, running)
	if err := os.Link(running, installed); err != nil {
		t.Fatal(err)
	}
	original := executables
	executables.running, executables.installed = running, installed
	t.Cleanup(func() { executables = original })
	var once sync.Once
	return func() {
		once.Do(func() {
			replacement := filepath.Join(bin, "brine.b")
			writeExecutable(t, replacement)
			if err := os.Rename(replacement, installed); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type staleInventoryFS struct{}

func (staleInventoryFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	switch path {
	case "/etc/os-release":
		return []byte("ID=ubuntu\nVERSION_ID=\"24.04\"\n"), nil
	case "/etc/machine-id":
		return []byte("0123456789abcdef0123456789abcdef\n"), nil
	case "/etc/ssh/ssh_host_ed25519_key.pub":
		return []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl root@box\n"), nil
	default:
		return nil, fs.ErrNotExist
	}
}

func (staleInventoryFS) ReadDir(context.Context, string) ([]fs.DirEntry, error) {
	return nil, fs.ErrNotExist
}

func (staleInventoryFS) Readlink(context.Context, string) (string, error) {
	return "", fs.ErrNotExist
}

type staleInventoryRunner struct{}

func (staleInventoryRunner) CaptureStdout(_ context.Context, _ int, name string, args ...string) (localexec.Capture, error) {
	if name == "uname" && len(args) == 1 && args[0] == "-m" {
		return localexec.Capture{Stdout: "x86_64\n"}, nil
	}
	return localexec.Capture{}, fs.ErrNotExist
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o755); err != nil { // #nosec G306 -- Stand-in executable in a test directory.
		t.Fatal(err)
	}
}
