package replication

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/systemd"
)

const (
	defaultControlSocketTimeout = 30 * time.Second
	controlSocketPollInterval   = 50 * time.Millisecond
	controlProbeTimeout         = 5 * time.Second
	controlResponseLimit        = 64 * 1024
	litestreamListURL           = "http://litestream.local/list"
	litestreamSyncURL           = "http://litestream.local/sync"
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

// WithStateRoot makes Start wait until the replica's control socket lists its
// database and completes a local /sync, which runs db.init (WAL, PERSIST_WAL,
// read lock) and writes the initial local L0 LTX segment.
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
	return s.waitControlSocket(ctx, name, s.controlSocketPath(name))
}

// ReplicaReady proves that the replica's control socket lists its database and
// completes a local /sync (db.init completed and local TXID > 0).
func (s *Services) ReplicaReady(ctx context.Context, name string) (bool, error) {
	if _, err := replicaService(name); err != nil {
		return false, err
	}
	if s.stateRoot == "" {
		return false, ErrPermit
	}
	client := newControlHTTPClient(s.controlSocketPath(name))
	defer client.CloseIdleConnections()
	if !probeReplicaReady(ctx, client) {
		return false, ErrPermit
	}
	return true, nil
}

func (s *Services) controlSocketPath(name string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(name, "brine-litestream-"), ".service")
	return filepath.Join(s.stateRoot, "replication", id, "control.sock")
}

func (s *Services) waitControlSocket(ctx context.Context, name, sock string) error {
	timeout := s.readyTimeout
	if timeout <= 0 {
		timeout = defaultControlSocketTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := newControlHTTPClient(sock)
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(controlSocketPollInterval)
	defer ticker.Stop()
	for {
		if probeReplicaReady(waitCtx, client) {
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

type controlListResponse struct {
	Databases []controlDatabase `json:"databases"`
}

type controlDatabase struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type controlSyncRequest struct {
	Path string `json:"path"`
}

type controlSyncResponse struct {
	TXID uint64 `json:"txid"`
}

func newControlHTTPClient(sock string) *http.Client {
	dialer := &net.Dialer{Timeout: time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sock)
		},
	}
	return &http.Client{Transport: transport}
}

func probeReplicaReady(ctx context.Context, client *http.Client) bool {
	probeCtx, cancel := context.WithTimeout(ctx, controlProbeTimeout)
	defer cancel()
	dbPath, ok := probeControlList(probeCtx, client)
	if !ok {
		return false
	}
	return probeControlSync(probeCtx, client, dbPath)
}

func probeControlList(ctx context.Context, client *http.Client) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, litestreamListURL, nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, controlResponseLimit+1))
	if err != nil || len(body) > controlResponseLimit || resp.StatusCode != http.StatusOK {
		return "", false
	}
	var list controlListResponse
	if json.Unmarshal(body, &list) != nil || len(list.Databases) != 1 {
		return "", false
	}
	db := list.Databases[0]
	if db.Path == "" || db.Status == "stopped" {
		return "", false
	}
	return db.Path, true
}

func probeControlSync(ctx context.Context, client *http.Client, dbPath string) bool {
	payload, err := json.Marshal(controlSyncRequest{Path: dbPath})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, litestreamSyncURL, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, controlResponseLimit+1))
	if err != nil || len(body) > controlResponseLimit || resp.StatusCode != http.StatusOK {
		return false
	}
	var syncResp controlSyncResponse
	if json.Unmarshal(body, &syncResp) != nil {
		return false
	}
	return syncResp.TXID > 0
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
