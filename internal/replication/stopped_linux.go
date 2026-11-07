//go:build linux

package replication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/ShaulLavo/brine/internal/localexec"
)

// ReplaceStopped publishes exact config/unit bytes under the caller's existing
// host and lifetime holds. It never acquires another hold or starts a service.
func (p ArtifactPublisher) ReplaceStopped(ctx context.Context, session localexec.Session, before, after Artifacts) error {
	name, err := ServiceName(before.Binding.BindingID)
	if err != nil || before.Binding.BindingID != after.Binding.BindingID || before.ServicePath != after.ServicePath {
		return ErrPublish
	}
	services := NewServices(session)
	stopped, err := services.ReplicaStopped(ctx, name)
	if err != nil || !stopped {
		return ErrPublish
	}
	if err = p.PublishConfig(ctx, after); err != nil {
		return err
	}
	sum := sha256.Sum256(before.Service)
	if err = p.ReplaceService(ctx, after, hex.EncodeToString(sum[:])); err != nil {
		return err
	}
	r, err := session.Execute(ctx, "/usr/bin/systemctl", []string{"--user", "daemon-reload"}, nil, true)
	if err != nil || r.ExitCode != 0 || r.Truncated {
		return ErrPublish
	}
	stopped, err = services.ReplicaStopped(ctx, name)
	if err != nil || !stopped {
		return ErrPublish
	}
	return nil
}
