//go:build linux

package enroll

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/result"
)

// RegistryLoginHostOperation runs as root through operator admin SSH. It
// checks the request against the enrollment's identity and host keys, then
// stores the login in registryauth.Path for the runner to read.
func RegistryLoginHostOperation(ctx context.Context, request RegistryLoginRequest) (_ RegistryLoginResponse, err error) {
	defer clear(request.Password)
	if os.Geteuid() != 0 || len(request.IdentityKey) != 32 {
		return RegistryLoginResponse{}, result.New(result.PolicyRefused, nil)
	}
	defer clear(request.IdentityKey)
	if !validRegistryLogin(request) {
		return RegistryLoginResponse{}, result.New(result.InvalidUsage, nil)
	}
	// The enrollment lock serializes logins with permissions changes and undo.
	lock, err := permissionLock(recordDir + "/lock")
	if err != nil {
		return RegistryLoginResponse{}, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	record, err := readRecord()
	if err != nil || record.ID == "" || record.Journal.Phase != Enrolled {
		return RegistryLoginResponse{}, errPermissionsRefused
	}
	if err = permissionIdentity(request.IdentityKey, request.HostKey); err != nil {
		return RegistryLoginResponse{}, err
	}
	writer := registryLoginWriter{path: registryauth.Path, gid: record.GID, load: registryauth.LoadFile, chown: (*os.File).Chown}
	changed, err := writer.store(ctx, request.Registry, request.credential())
	if err != nil {
		return RegistryLoginResponse{}, err
	}
	return RegistryLoginResponse{Registry: request.Registry, Username: request.Username, Changed: changed}, nil
}

// registryLoginWriter replaces the credential file atomically: root owner,
// the runner's group, mode 0640, in the enrollment-owned /etc/brine.
type registryLoginWriter struct {
	path  string
	gid   int
	load  func(context.Context, string) (map[string]registryauth.Credential, error)
	chown func(f *os.File, uid, gid int) error
}

func (w registryLoginWriter) store(ctx context.Context, registry string, credential registryauth.Credential) (bool, error) {
	if err := protectedParents(w.path); err != nil {
		return false, result.New(result.DependencyMissing, err)
	}
	return w.merge(ctx, registry, credential)
}

// merge adds or replaces one registry's login and keeps every other one.
func (w registryLoginWriter) merge(ctx context.Context, registry string, credential registryauth.Credential) (bool, error) {
	creds, err := w.load(ctx, w.path)
	if err != nil {
		// A file readers would refuse is not silently replaced; the operator
		// inspects it first.
		return false, result.New(result.DependencyMissing, err)
	}
	creds[registry] = credential
	raw, err := registryauth.Encode(creds)
	if err != nil {
		return false, result.New(result.InvalidUsage, err)
	}
	defer clear(raw)
	if w.current(raw) {
		return false, nil
	}
	return true, w.replace(raw)
}

// current reports whether the file already holds raw with the right owner.
func (w registryLoginWriter) current(raw []byte) bool {
	info, err := os.Lstat(w.path)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Gid) != w.gid || info.Mode().Perm() != registryauth.Mode {
		return false
	}
	existing, err := boundedRead(w.path)
	defer clear(existing)
	return err == nil && bytes.Equal(existing, raw)
}

func (w registryLoginWriter) replace(raw []byte) error {
	dir := filepath.Dir(w.path)
	f, err := os.CreateTemp(dir, ".registry-auth-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	// Owner and mode are set before any secret byte is written.
	if err = errors.Join(w.chown(f, 0, w.gid), f.Chmod(registryauth.Mode)); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = writeSync(f, raw); err != nil {
		return err
	}
	if err = os.Rename(tmp, w.path); err != nil {
		return err
	}
	d, err := os.Open(dir) // #nosec G304 -- The fixed credential directory, checked by protectedParents.
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
