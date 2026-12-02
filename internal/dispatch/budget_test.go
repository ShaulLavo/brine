package dispatch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

type delayedRequestReader struct {
	io.Reader
	delay   time.Duration
	started time.Time
}

func (r *delayedRequestReader) Read(data []byte) (int, error) {
	if r.started.IsZero() {
		r.started = time.Now()
	}
	time.Sleep(r.delay)
	r.delay = 0
	return r.Reader.Read(data)
}

func TestStandardHostBudgetIncludesRequestRead(t *testing.T) {
	request := []byte(`{"schema_version":1,"op":"ping","request_id":"test","args":{}}` + "\n")
	reader := &delayedRequestReader{Reader: bytes.NewReader(request), delay: 200 * time.Millisecond}
	server := NewServer("fixture", nil)
	var deadline time.Time
	server.Factory = func(ctx context.Context, _ string) (*Server, error) {
		deadline, _ = ctx.Deadline()
		return nil, nil
	}
	started := time.Now()
	response, err := server.Handle(t.Context(), reader)
	// The host takes its start before reading, so a deadline set after the
	// delayed read would land past the read's start plus the budget.
	if err != nil || !response.OK || deadline.Before(started.Add(RequestTimeout)) || deadline.After(reader.started.Add(RequestTimeout)) {
		t.Fatal("standard host deadline restarted after request read", err)
	}
}

func TestOperationBudgetsKeepStandardCallsShort(t *testing.T) {
	for _, operation := range []string{"ping", "inventory", "operation", "status", "logs", "foreign"} {
		if OperationTimeout(operation) != 15*time.Second || CallTimeout(operation) != 15*time.Second {
			t.Fatal("unrelated operation gained a review budget", operation)
		}
	}
	for _, operation := range []string{"plan", "lifecycle", "rollback", "deploy_state", "deploy_checkpoint", "data_prepare_plan"} {
		if OperationTimeout(operation) != PlanWorkTimeout || CallTimeout(operation) != RequestTimeout+PlanWorkTimeout+ReviewCleanupTimeout+SSHConnectTimeout {
			t.Fatal("planning budget does not cover inventory and image resolution", operation)
		}
	}
}

func TestRequestReadCancellationRemainsBoundedBeforeOperation(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	done := make(chan error, 1)
	go func() { _, err := readRequest(parent, reader); done <- err }()
	if _, err := writer.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("request read lost parent cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled request read remained open")
	}
}
