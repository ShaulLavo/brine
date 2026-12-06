package replication

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
)

func TestReplicaStoppedRequiresNoServiceProcessesOrManagerJob(t *testing.T) {
	base := "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlPID=0\nControlGroup=\nJob=\n"
	cases := map[string]string{
		"stopped":     base,
		"main-pid":    strings.Replace(base, "MainPID=0", "MainPID=17", 1),
		"control-pid": strings.Replace(base, "ControlPID=0", "ControlPID=17", 1),
		"pending-job": strings.Replace(base, "Job=", "Job=27", 1),
		"live-group":  strings.Replace(base, "ControlGroup=", "ControlGroup=/live/group", 1),
		"active":      strings.Replace(base, "ActiveState=inactive", "ActiveState=active", 1),
		"duplicate":   base + "MainPID=0\n",
		"missing":     strings.Replace(base, "ControlPID=0\n", "", 1),
	}
	for name, output := range cases {
		t.Run(name, func(t *testing.T) {
			checkReplicaStoppedCase(t, output, name == "stopped")
		})
	}
}

func checkReplicaStoppedCase(t *testing.T, output string, wantStopped bool) {
	t.Helper()
	e := &barrierExec{result: localexec.Result{Stdout: output}}
	session, err := localexec.NewSession(e, 1000, "/srv/state", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServices(session)
	stopped, err := s.ReplicaStopped(context.Background(), "brine-litestream-"+strings.Repeat("2", 32)+".service")
	if wantStopped {
		if err != nil || !stopped {
			t.Fatal("complete stopped proof refused")
		}
		return
	}
	if err == nil && stopped {
		t.Fatal("incomplete stopped proof accepted")
	}
}

type startServicesExec struct {
	showOutput string
}

func (e startServicesExec) Execute(_ context.Context, cmd localexec.Command) (localexec.Result, error) {
	if len(cmd.Args) >= 4 && cmd.Args[1] == "show" && strings.Contains(cmd.Args[3], "NRestarts") {
		return localexec.Result{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\nNRestarts=0\nActiveEnterTimestampMonotonic=0\n"}, nil
	}
	if len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
		return localexec.Result{Stdout: e.showOutput}, nil
	}
	return localexec.Result{}, nil
}

func newControlSocketTestRoot(t *testing.T, id string) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "brine-rs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockDir := filepath.Join(dir, "replication", id)
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, filepath.Join(sockDir, "control.sock")
}

func startControlHTTPServer(t *testing.T, sock string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	go func() { _ = srv.Serve(ln) }()
}

func newActiveServices(t *testing.T, root string, timeout time.Duration) *Services {
	t.Helper()
	active := "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=42\nControlPID=0\nControlGroup=/live\nJob=\n"
	session, err := localexec.NewSession(startServicesExec{showOutput: active}, 1000, root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServices(session).WithStateRoot(root)
	s.readyTimeout = timeout
	return s
}

func TestServicesStartWaitsForListAndLocalSync(t *testing.T) {
	id := strings.Repeat("2", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, sock := newControlSocketTestRoot(t, id)
	s := newActiveServices(t, root, 5*time.Second)

	const wantDBPath = "/srv/data/apps/app.db"
	var listCalls, syncCalls atomic.Int32
	var badRequest atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		n := listCalls.Add(1)
		if r.Method != http.MethodGet {
			badRequest.Store(true)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if n == 1 {
			_, _ = w.Write([]byte(`{"databases":[{"path":"` + wantDBPath + `","status":"stopped"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"databases":[{"path":"` + wantDBPath + `","status":"running"}]}`))
	})
	mux.HandleFunc("/sync", func(w http.ResponseWriter, r *http.Request) {
		n := syncCalls.Add(1)
		var body struct {
			Path string `json:"path"`
			Wait bool   `json:"wait"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || body.Path != wantDBPath || body.Wait {
			badRequest.Store(true)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if n == 2 {
			_, _ = w.Write([]byte(`{"db_path":"` + wantDBPath + `","txid":0,"replica_txid":0,"duration_ms":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"db_path":"` + wantDBPath + `","txid":1,"replica_txid":0,"duration_ms":1}`))
	})
	startControlHTTPServer(t, sock, mux)

	if err := s.Start(t.Context(), serviceName); err != nil {
		t.Fatalf("Start failed waiting for replica readiness: %v", err)
	}
	if badRequest.Load() {
		t.Fatal("probe sent unexpected HTTP method, db path, or wait=true")
	}
	if listCalls.Load() < 4 || syncCalls.Load() != 3 {
		t.Fatalf("Start returned early: listCalls=%d syncCalls=%d", listCalls.Load(), syncCalls.Load())
	}
}

func TestServicesStartDoesNotReleaseOnRawOpenSocket(t *testing.T) {
	id := strings.Repeat("5", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, sock := newControlSocketTestRoot(t, id)
	s := newActiveServices(t, root, 200*time.Millisecond)

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go acceptAndClose(ln)

	if err := s.Start(t.Context(), serviceName); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start returned %v on raw open socket, want context.DeadlineExceeded", err)
	}
}

func acceptAndClose(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_ = conn.Close()
	}
}

func TestServicesStartDoesNotReleaseWhenSyncNotReady(t *testing.T) {
	id := strings.Repeat("6", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, sock := newControlSocketTestRoot(t, id)
	s := newActiveServices(t, root, 200*time.Millisecond)

	var syncCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"databases":[{"path":"/srv/data/app.db","status":"running"}]}`))
	})
	mux.HandleFunc("/sync", func(w http.ResponseWriter, _ *http.Request) {
		syncCalls.Add(1)
		_, _ = w.Write([]byte(`{"db_path":"/srv/data/app.db","txid":0,"replica_txid":0,"duration_ms":1}`))
	})
	startControlHTTPServer(t, sock, mux)

	if err := s.Start(t.Context(), serviceName); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start returned %v when /sync txid=0, want context.DeadlineExceeded", err)
	}
	if syncCalls.Load() == 0 {
		t.Fatal("Start never probed /sync")
	}
}

func TestServicesStartFailsFastWhenReplicaStops(t *testing.T) {
	id := strings.Repeat("3", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, _ := newControlSocketTestRoot(t, id)
	failed := "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nControlPID=0\nControlGroup=\nJob=\n"
	session, err := localexec.NewSession(startServicesExec{showOutput: failed}, 1000, root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServices(session).WithStateRoot(root)
	s.readyTimeout = 10 * time.Second

	if err := s.Start(t.Context(), serviceName); !errors.Is(err, ErrPermit) {
		t.Fatalf("Start returned %v, want ErrPermit", err)
	}
}

func TestServicesStartTimesOutWithoutControlSocket(t *testing.T) {
	id := strings.Repeat("4", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, _ := newControlSocketTestRoot(t, id)
	s := newActiveServices(t, root, 150*time.Millisecond)

	if err := s.Start(t.Context(), serviceName); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start returned %v, want context.DeadlineExceeded", err)
	}
}

func TestServicesReplicaReadyRequiresListAndLocalSync(t *testing.T) {
	id := strings.Repeat("7", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, sock := newControlSocketTestRoot(t, id)
	s := newActiveServices(t, root, time.Second)

	if ready, err := s.ReplicaReady(t.Context(), serviceName); ready || !errors.Is(err, ErrPermit) {
		t.Fatalf("missing socket: ready=%v err=%v, want false ErrPermit", ready, err)
	}
	var synced atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"databases":[{"path":"/srv/data/app.db","status":"replicating"}]}`))
	})
	mux.HandleFunc("/sync", func(w http.ResponseWriter, _ *http.Request) {
		if !synced.Load() {
			_, _ = w.Write([]byte(`{"txid":0}`))
			return
		}
		_, _ = w.Write([]byte(`{"txid":1}`))
	})
	startControlHTTPServer(t, sock, mux)

	if ready, err := s.ReplicaReady(t.Context(), serviceName); ready || !errors.Is(err, ErrPermit) {
		t.Fatalf("txid=0: ready=%v err=%v, want false ErrPermit", ready, err)
	}
	synced.Store(true)
	if ready, err := s.ReplicaReady(t.Context(), serviceName); !ready || err != nil {
		t.Fatalf("txid=1: ready=%v err=%v, want true nil", ready, err)
	}
}
