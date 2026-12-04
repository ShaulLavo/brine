package spec

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Delivered file limits. Every plan request carries file bytes inline and every
// stored plan retains them, so they stay far below the dispatcher request bound.
const (
	MaxFiles          = 16
	MaxFileBytes      = 64 << 10
	MaxTotalFileBytes = 128 << 10
	maxFilePathBytes  = 1024
)

// File is one read-only file delivered into the container. Source is a client
// path relative to brine.toml and is not hash material. Content and SHA256 are
// set by the client read or by the host's ResolveFiles.
type File struct {
	Path    string
	Source  string
	SHA256  string
	Content []byte
}

type rawFile struct {
	Path   any `toml:"path"`
	Source any `toml:"source"`
}

var filePathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._@+-]+)+$`)

// reservedFilePaths are owned by the kernel, Podman or Podman secret mounts.
var reservedFilePaths = []string{"/proc", "/sys", "/dev", "/run/secrets", "/run/.containerenv", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf"}

// ValidFilePath accepts an absolute canonical container path in a portable
// character set. Quadlet's Volume line therefore needs no escaping.
func ValidFilePath(p string) bool {
	if len(p) > maxFilePathBytes || !filePathPattern.MatchString(p) || path.Clean(p) != p {
		return false
	}
	for _, reserved := range reservedFilePaths {
		if pathsOverlap(p, reserved) {
			return false
		}
	}
	return true
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// HoldsPrivateKey reports a PEM private key block. Files are public
// configuration; key material must travel as a secret.
func HoldsPrivateKey(content []byte) bool {
	return bytes.Contains(content, []byte("PRIVATE KEY-----"))
}

func fileDigest(content []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(content))
}

func validateFiles(raw []*rawFile, app *App) error {
	if len(raw) > MaxFiles {
		return refusal("spec.invalid_file", "files", "at most 16 files are supported")
	}
	for _, r := range raw {
		if r == nil {
			return refusal("spec.invalid_file", "files", "invalid file declaration")
		}
		target, err := text(r.Path, "files.path")
		if err != nil {
			return err
		}
		source, err := text(r.Source, "files.source")
		if err != nil {
			return err
		}
		if !ValidFilePath(target) {
			return refusal("spec.invalid_file", "files.path", "expected an absolute clean container path outside reserved runtime paths")
		}
		if !validSchemaPath(source) || strings.ContainsFunc(source, unicode.IsControl) {
			return refusal("spec.invalid_file", "files.source", "expected a clean relative path inside the brine.toml directory")
		}
		app.Files = append(app.Files, File{Path: target, Source: source})
	}
	slices.SortFunc(app.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return checkFileOverlaps(app.Files, app.Databases)
}

func checkFileOverlaps(files []File, databases []Database) error {
	for i, f := range files {
		for _, other := range files[i+1:] {
			if pathsOverlap(f.Path, other.Path) {
				return refusal("spec.invalid_file", "files.path", "file paths must not repeat or nest")
			}
		}
		for _, database := range databases {
			if pathsOverlap(f.Path, string(database.MountPath)) {
				return refusal("spec.invalid_file", "files.path", "file paths must not overlap database mount paths")
			}
		}
	}
	return nil
}

func checkFileContent(files []File) error {
	total := 0
	for _, f := range files {
		total += len(f.Content)
		if len(f.Content) > MaxFileBytes || total > MaxTotalFileBytes {
			return refusal("spec.file_too_large", "files", "files are limited to 64 KiB each and 128 KiB in total")
		}
		if HoldsPrivateKey(f.Content) {
			return refusal("spec.file_secret", "files", "files are public configuration; deliver private keys as secrets")
		}
	}
	return nil
}

// readFiles is the client-side read of declared sources, beside brine.toml.
func (app *App) readFiles(filename string) error {
	for i := range app.Files {
		content, err := readRelativeFile(filepath.Dir(filename), filepath.FromSlash(app.Files[i].Source), MaxFileBytes)
		if err != nil {
			return refusal("spec.file_source", "files.source", "cannot read a bounded regular file")
		}
		app.Files[i].Content = content
		app.Files[i].SHA256 = fileDigest(content)
	}
	return checkFileContent(app.Files)
}

// DeliveredFile is the wire shape of one file in a plan request: exactly
// {"path", "content"}, content a padded standard base64 string.
type DeliveredFile struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
}

// MarshalJSON always encodes content as a string, also for an empty file.
func (f DeliveredFile) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}{f.Path, base64.StdEncoding.EncodeToString(f.Content)})
}

// DeliveredFiles returns the plan-request payload for resolved files.
func (app App) DeliveredFiles() []DeliveredFile {
	out := make([]DeliveredFile, 0, len(app.Files))
	for _, f := range app.Files {
		out = append(out, DeliveredFile{Path: f.Path, Content: slices.Clone(f.Content)})
	}
	return out
}

// ResolveFiles binds host-received bytes to the declared paths. The host never
// opens Source; it recomputes every digest from the delivered bytes.
func (app *App) ResolveFiles(delivered []DeliveredFile) error {
	if len(delivered) != len(app.Files) {
		return refusal("spec.file_source", "files", "delivered files do not match declared files")
	}
	for _, d := range delivered {
		i := slices.IndexFunc(app.Files, func(f File) bool { return f.Path == d.Path })
		if i < 0 || app.Files[i].SHA256 != "" {
			return refusal("spec.file_source", "files", "delivered files do not match declared files")
		}
		app.Files[i].Content = slices.Clone(d.Content)
		app.Files[i].SHA256 = fileDigest(d.Content)
	}
	return checkFileContent(app.Files)
}

// ValidateFiles checks files reconstructed from normalized input, where Source
// is absent. Digests must match content.
func ValidateFiles(files []File, databases []Database) error {
	if len(files) > MaxFiles {
		return refusal("spec.invalid_file", "files", "at most 16 files are supported")
	}
	for _, f := range files {
		if !ValidFilePath(f.Path) || f.SHA256 != fileDigest(f.Content) {
			return refusal("spec.invalid_file", "files", "invalid delivered file")
		}
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	if err := checkFileOverlaps(sorted, databases); err != nil {
		return err
	}
	return checkFileContent(sorted)
}
