//go:build linux

package registryauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Load reads the credential file at Path. A missing file means anonymous
// pulls: it returns an empty map and no error.
func Load(ctx context.Context) (map[string]Credential, error) {
	return LoadFile(ctx, Path)
}

// LoadFile reads one credential file after checking that root owns it and
// every parent, that no one else can write any of them, and that the file
// itself is not world-readable. A file that fails these checks is refused,
// never ignored, so a planted or loosened file cannot pass as anonymous.
func LoadFile(ctx context.Context, path string) (map[string]Credential, error) {
	creds, _, err := loadFile(ctx, path)
	return creds, err
}

func loadFile(ctx context.Context, path string) (map[string]Credential, bool, error) {
	raw, err := readTrusted(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Credential{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer clear(raw)
	creds, err := Parse(raw)
	return creds, err == nil, err
}

// EmptyAuthFile is what Podman reads when the host stores no logins.
const EmptyAuthFile = "{\"auths\":{}}\n"

// RunnerAuthFile returns the source of Podman's --authfile for the runner
// with this uid, for one fully qualified image reference. Podman always gets
// one explicitly, so it never falls back to its runtime auth file or
// ~/.docker/config.json, which the resolver never reads. With stored logins
// it is Path, once Load accepts it. Without them it is an empty auth file in
// the runner's runtime directory (the XDG_RUNTIME_DIR its Podman uses, outside
// the state and home trees whose exact contents Brine checks); it is rewritten
// whenever its bytes differ.
//
// When the file holds a login for the image's registry, the registry's
// challenge is checked again with CheckRealm before Podman runs, so Podman's
// own token exchange starts from a realm planning would accept.
func RunnerAuthFile(uid uint32) func(context.Context, string) (string, error) {
	empty := "/run/user/" + strconv.FormatUint(uint64(uid), 10) + "/brine-registry-auth-empty.json"
	client := pingClient(nil)
	return func(ctx context.Context, reference string) (string, error) {
		return podmanAuthFile(ctx, Path, empty, reference, client)
	}
}

func podmanAuthFile(ctx context.Context, path, empty, reference string, client *http.Client) (string, error) {
	creds, present, err := loadFile(ctx, path)
	if err != nil {
		return "", err
	}
	return chooseAuthFile(ctx, creds, present, path, empty, reference, client)
}

// chooseAuthFile checks the realm of a logged-in registry, then names the
// credential file, or the empty one when there is no file.
func chooseAuthFile(ctx context.Context, creds map[string]Credential, present bool, path, empty, reference string, client *http.Client) (string, error) {
	registry, _, qualified := strings.Cut(reference, "/")
	if !qualified || !registryPattern.MatchString(registry) {
		return "", errors.New("registryauth: image reference names no registry")
	}
	if _, ok := creds[CredentialKey(registry)]; ok {
		if err := CheckRealm(ctx, client, registry); err != nil {
			return "", err
		}
	}
	if present {
		return path, nil
	}
	if err := writeEmpty(empty); err != nil {
		return "", err
	}
	return empty, nil
}

func writeEmpty(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errUntrusted
	}
	// #nosec G304 -- The caller's fixed private state path; a symlink is refused below.
	if f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, int64(len(EmptyAuthFile))+1))
		info, statErr := f.Stat()
		_ = f.Close()
		if readErr == nil && statErr == nil && info.Mode().IsRegular() && string(raw) == EmptyAuthFile {
			return nil
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".registry-auth-empty-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.WriteString(EmptyAuthFile)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// pingClient never follows a redirect, so the check sees exactly the
// challenge the registry origin sends.
func pingClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = &http.Transport{Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, DisableKeepAlives: true}
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

var errUntrusted = errors.New("registryauth: untrusted credential file")

func readTrusted(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errUntrusted
	}
	if err := trustedParents(path); err != nil {
		return nil, err
	}
	// #nosec G304 -- Fixed credential path; parents and the opened inode are checked.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := trustedFile(info); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, FileLimit+1))
	if err != nil || len(raw) > FileLimit {
		clear(raw)
		return nil, errUntrusted
	}
	return raw, nil
}

func trustedParents(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return errUntrusted
		}
		if dir == "/" {
			return nil
		}
	}
}

// trustedFile accepts only a root-owned, single-link, mode-0640 regular file.
func trustedFile(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Uid != 0 || st.Nlink != 1 || info.Mode().Perm() != Mode || info.Size() > FileLimit {
		return errUntrusted
	}
	return nil
}
