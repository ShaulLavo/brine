package replication

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
)

func TestReplicaStoppedRequiresNoServiceProcessesOrManagerJob(t *testing.T) {
	base := "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=0\nControlPID=0\nControlGroup=\nJob=\n"
	for name, output := range map[string]string{"stopped": base, "main-pid": strings.Replace(base, "MainPID=0", "MainPID=17", 1), "control-pid": strings.Replace(base, "ControlPID=0", "ControlPID=17", 1), "pending-job": strings.Replace(base, "Job=", "Job=27", 1), "live-group": strings.Replace(base, "ControlGroup=", "ControlGroup=/live/group", 1), "active": strings.Replace(base, "ActiveState=inactive", "ActiveState=active", 1), "duplicate": base + "MainPID=0\n", "missing": strings.Replace(base, "ControlPID=0\n", "", 1)} {
		t.Run(name, func(t *testing.T) {
			e := &barrierExec{result: localexec.Result{Stdout: output}}
			session, err := localexec.NewSession(e, 1000, "/srv/state", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			s := NewServices(session)
			stopped, err := s.ReplicaStopped(context.Background(), "brine-litestream-"+strings.Repeat("2", 32)+".service")
			if name == "stopped" {
				if err != nil || !stopped {
					t.Fatal("complete stopped proof refused")
				}
			} else if err == nil && stopped {
				t.Fatal("incomplete stopped proof accepted")
			}
		})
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

func TestServicesStartWaitsForControlSocket(t *testing.T) {
	id := strings.Repeat("2", 32)
	serviceName := "brine-litestream-" + id + ".service"
	root, sock := newControlSocketTestRoot(t, id)
	active := "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=42\nControlPID=0\nControlGroup=/live\nJob=\n"
	session, err := localexec.NewSession(startServicesExec{showOutput: active}, 1000, root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServices(session).WithStateRoot(root)
	s.readyTimeout = 5 * time.Second

	listenDone := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			listenDone <- err
			return
		}
		defer func() { _ = ln.Close() }()
		listenDone <- nil
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()

	if err := s.Start(t.Context(), serviceName); err != nil {
		t.Fatalf("Start failed waiting for control socket: %v", err)
	}
	if err := <-listenDone; err != nil {
		t.Fatalf("listen on control socket: %v", err)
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
	active := "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=42\nControlPID=0\nControlGroup=/live\nJob=\n"
	session, err := localexec.NewSession(startServicesExec{showOutput: active}, 1000, root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServices(session).WithStateRoot(root)
	s.readyTimeout = 150 * time.Millisecond

	if err := s.Start(t.Context(), serviceName); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start returned %v, want context.DeadlineExceeded", err)
	}
}
