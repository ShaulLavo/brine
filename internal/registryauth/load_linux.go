//go:build linux

package registryauth

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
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
	raw, err := readTrusted(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Credential{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return Parse(raw)
}

// PodmanAuthFile returns Path for Podman's --authfile once Load accepts it,
// or "" when no credentials are stored. Podman reads the same bytes the
// resolver checked.
func PodmanAuthFile(ctx context.Context) (string, error) {
	return podmanAuthFile(ctx, Path)
}

func podmanAuthFile(ctx context.Context, path string) (string, error) {
	creds, err := LoadFile(ctx, path)
	if err != nil {
		return "", err
	}
	if len(creds) == 0 {
		return "", nil
	}
	return path, nil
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
