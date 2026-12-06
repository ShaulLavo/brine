// Package buildsource names the exact source a Brine binary was built from.
package buildsource

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime/debug"
)

// Identity is what a binary can truthfully claim about its own source.
// Source is the comparable identity, version plus VCS revision. It is nil when
// the build has no revision stamp or was built from a modified tree, because
// neither names a reproducible source.
type Identity struct {
	Version  string  `json:"version"`
	Source   *string `json:"source"`
	Revision *string `json:"revision"`
	Modified bool    `json:"modified"`
}

// FromSettings derives an identity from Go build settings.
func FromSettings(version string, settings []debug.BuildSetting) Identity {
	identity := Identity{Version: version}
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision := setting.Value
			identity.Revision = &revision
		case "vcs.modified":
			identity.Modified = setting.Value == "true"
		}
	}
	if identity.Revision == nil || *identity.Revision == "" || identity.Modified {
		return identity
	}
	source := version + "+" + *identity.Revision
	identity.Source = &source
	return identity
}

// Unclaimed explains why Source is nil, or returns "" when it is set.
func (i Identity) Unclaimed() string {
	if i.Source != nil {
		return ""
	}
	if i.Modified {
		return "built from a modified tree"
	}
	return "no VCS revision recorded"
}

// FileSHA256 returns the lowercase hex SHA-256 of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- Callers hash their own executable or a fixed Brine path.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// BytesSHA256 returns the lowercase hex SHA-256 of raw.
func BytesSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ExecutableSHA256 hashes the running executable, the `build` a host reports.
func ExecutableSHA256() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return FileSHA256(path)
}
