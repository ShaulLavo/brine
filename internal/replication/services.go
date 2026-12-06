package replication

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/systemd"
)

const (
	defaultControlSocketTimeout = 30 * time.Second
	controlSocketPollInterval   = 50 * time.Millisecond
)

type Services struct {
	session      localexec.Session
	client       *systemd.Client
	stateRoot    string
	readyTimeout time.Duration
}

func NewServices(session localexec.Session) *Services {
	return &Services{session: session, client: systemd.New(session)}
}

// WithStateRoot makes Start wait until the replica's control socket accepts
// connections, which Litestream creates only after opening the database in WAL
// mode and pinning its WAL/SHM siblings.
func (s *Services) WithStateRoot(stateRoot string) *Services {
	next := *s
	next.stateRoot = stateRoot
	return &next
}
func replicaService(name string) (systemd.Unit, error) {
	id := strings.TrimSuffix(strings.TrimPrefix(name, "brine-litestream-"), ".service")
	expected, err := ServiceName(id)
	if err != nil || expected != name {
		return systemd.Unit{}, ErrInvalid
	}
	return systemd.ParseUnit(name)
}
func (s *Services) Start(ctx context.Context, name string) error {
	unit, err := replicaService(name)
	if err != nil {
		return err
	}
	if err := s.client.Start(ctx, unit); err != nil {
		return err
	}
	if s.stateRoot == "" {
		return nil
	}
	id := strings.TrimSuffix(strings.TrimPrefix(name, "brine-litestream-"), ".service")
	sock := filepath.Join(s.stateRoot, "replication", id, "control.sock")
	return s.waitControlSocket(ctx, name, sock)
}

func (s *Services) waitControlSocket(ctx context.Context, name, sock string) error {
	timeout := s.readyTimeout
	if timeout <= 0 {
		timeout = defaultControlSocketTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(controlSocketPollInterval)
	defer ticker.Stop()
	for {
		if probeControlSocket(waitCtx, sock) {
			return nil
		}
		if stopped, err := s.ReplicaStopped(waitCtx, name); err == nil && stopped {
			return ErrPermit
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func probeControlSocket(ctx context.Context, sock string) bool {
	dialCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "unix", sock)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
func (s *Services) Stop(ctx context.Context, name string) error {
	unit, err := replicaService(name)
	if err != nil {
		return err
	}
	return s.client.Stop(ctx, unit)
}
func (s *Services) ReplicaStopped(ctx context.Context, name string) (bool, error) {
	if _, err := replicaService(name); err != nil {
		return false, err
	}
	r, err := s.session.Execute(ctx, "/usr/bin/systemctl", []string{"--user", "show", name, "--property=LoadState,ActiveState,SubState,MainPID,ControlPID,ControlGroup,Job"}, nil, false)
	if err != nil || r.ExitCode != 0 || r.Truncated {
		return false, ErrPermit
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return false, ErrPermit
		}
		switch key {
		case "LoadState", "ActiveState", "SubState", "MainPID", "ControlPID", "ControlGroup", "Job":
		default:
			return false, ErrPermit
		}
		if _, seen := fields[key]; seen {
			return false, ErrPermit
		}
		fields[key] = value
	}
	if len(fields) != 7 || fields["LoadState"] != "loaded" || fields["MainPID"] != "0" || fields["ControlPID"] != "0" || fields["ControlGroup"] != "" || fields["Job"] != "" {
		return false, ErrPermit
	}
	if fields["ActiveState"] == "inactive" && fields["SubState"] == "dead" {
		return true, nil
	}
	if fields["ActiveState"] == "failed" && fields["SubState"] == "failed" {
		return true, nil
	}
	return false, ErrPermit
}
