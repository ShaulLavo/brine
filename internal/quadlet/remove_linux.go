package quadlet

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
)

func (m *Manager) verifyRemove(ctx context.Context, name, hash string) error {
	return m.verifyRemoval(ctx, name, hash, false)
}
func (m *Manager) verifyRemoval(ctx context.Context, name, hash string, archived bool) error {
	if !unitNamePattern.MatchString(name) || !hashPattern.MatchString(hash) {
		return errors.New("quadlet: invalid removal intent")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.checkDirectories(); err != nil {
		return err
	}
	data, present, err := m.readArtifact(filepath.Join(ActiveDirectory, name))
	if err != nil {
		return err
	}
	return verifyRemovalBytes(data, present, hash, archived)
}
func verifyRemovalBytes(data []byte, present bool, hash string, archived bool) error {
	if !present {
		if archived {
			return refuseOwnership(Unrecorded)
		}
		return nil
	}
	if err := checkExpected(data, present, hash); err != nil {
		return err
	}
	line, _, _ := bytes.Cut(data, []byte("\n"))
	if !strings.HasPrefix(string(line), marker) || !hashPattern.MatchString(strings.TrimPrefix(string(line), marker)) {
		return refuseOwnership(Unrecorded)
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		key = strings.TrimSpace(key)
		if !archived && ok && (key == "Volume" && !deliveredFileVolume(value) || key == "Mount" || key == "ReadWritePaths") {
			return plan.ErrPersistentData
		}
	}
	return nil
}

// deliveredFileVolume recognizes a read-only store mount rendered for
// [[files]]. Those hold no app data, so stateless removal may proceed.
func deliveredFileVolume(value string) bool {
	parts := strings.Split(value, ":")
	if len(parts) != 3 || parts[2] != "ro" || !spec.ValidFilePath(parts[1]) {
		return false
	}
	app := strings.TrimPrefix(parts[0], appfiles.HostRoot+"/")
	app, _, _ = strings.Cut(app, "/")
	return appfiles.IsHostPath(app, parts[0])
}

func (m *Manager) VerifyRemove(ctx context.Context, name, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verifyRemove(ctx, name, hash)
}

func (m *Manager) Remove(ctx context.Context, name, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.verifyRemove(ctx, name, hash); err != nil {
		return err
	}
	return m.replace(ctx, name, hash, "", nil, false)
}

// VerifyArchiveRemove requires the exact recorded persistent artifact to remain
// present. Callers must hold archive fences and independently prove quiescence.
func (m *Manager) VerifyArchiveRemove(ctx context.Context, name, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verifyRemoval(ctx, name, hash, true)
}

// RemoveArchived removes only the owned unit, never its mounted data.
func (m *Manager) RemoveArchived(ctx context.Context, name, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.verifyRemoval(ctx, name, hash, true); err != nil {
		return err
	}
	return m.replace(ctx, name, hash, "", nil, false)
}

// InspectArchiveRemove distinguishes verified presence from affirmative absence.
// Absence grants no ordinary remove authority; only a retained archive intent can
// adopt it. Present but changed artifacts always refuse.
func (m *Manager) InspectArchiveRemove(ctx context.Context, name, hash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !unitNamePattern.MatchString(name) || !hashPattern.MatchString(hash) {
		return false, refuseOwnership(Unrecorded)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, directory := range []string{ActiveDirectory, stagingDirectory} {
		if err := m.verifyDirectories(directory); err != nil {
			return false, err
		}
	}
	data, present, err := m.readArtifact(filepath.Join(ActiveDirectory, name))
	if err != nil || !present {
		return false, err
	}
	return true, verifyRemovalBytes(data, present, hash, true)
}

// VerifyRemove checks removal ownership read-only without creating or syncing
// directories. Missing or unsafe parent directories refuse.
func VerifyRemove(ctx context.Context, home, name, hash string) error {
	return verifyRemovalReadOnlyPath(ctx, home, name, hash, false)
}

// VerifyArchiveRemove checks archived removal ownership read-only without
// creating or syncing directories.
func VerifyArchiveRemove(ctx context.Context, home, name, hash string) error {
	return verifyRemovalReadOnlyPath(ctx, home, name, hash, true)
}

func verifyRemovalReadOnlyPath(ctx context.Context, home, name, hash string, archived bool) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return (&Manager{root: root}).verifyRemovalReadOnly(ctx, name, hash, archived)
}

func (m *Manager) verifyRemovalReadOnly(ctx context.Context, name, hash string, archived bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !unitNamePattern.MatchString(name) || !hashPattern.MatchString(hash) {
		return errors.New("quadlet: invalid removal intent")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, directory := range []string{ActiveDirectory, stagingDirectory} {
		if err := m.verifyDirectories(directory); err != nil {
			return err
		}
	}
	data, present, err := m.readArtifact(filepath.Join(ActiveDirectory, name))
	if err != nil {
		return err
	}
	return verifyRemovalBytes(data, present, hash, archived)
}

// InspectArchiveRemove opens an existing manager namespace without creating
// directories or invoking a validator, reload or any effect-replay path.
func InspectArchiveRemove(ctx context.Context, home, name, hash string) (present bool, err error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	manager := Manager{root: root}
	return manager.InspectArchiveRemove(ctx, name, hash)
}
