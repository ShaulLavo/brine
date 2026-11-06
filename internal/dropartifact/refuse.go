package dropartifact

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ShaulLavo/brine/internal/result"
)

// Error exposes only fixed fields. Unwrap preserves the standard result code.
type Error struct {
	Code  result.Code
	Field string
	cause error
}

func (e *Error) Error() string  { return "Drop artifact refused: " + e.Field }
func (e *Error) Unwrap() error  { return result.New(e.Code, e.cause) }
func refuse(field string) error { return &Error{Code: result.InvalidUsage, Field: field} }
func limit(field string) error  { return &Error{Code: result.PolicyRefused, Field: field} }
func filesystem(err error) error {
	return &Error{Code: result.RecoveryRequired, Field: "artifact.destination", cause: err}
}

func cleanName(name string, directory bool, bounds Limits) (string, error) {
	name = strings.TrimPrefix(name, "./")
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" || !utf8.ValidString(name) || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:") {
		return "", refuse("artifact.path")
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", refuse("artifact.path")
	}
	if len(name) > bounds.PathBytes {
		return "", limit("artifact.path_bytes")
	}
	parts := strings.Split(name, "/")
	if len(parts) > bounds.Depth {
		return "", limit("artifact.depth")
	}
	for i, part := range parts {
		if err := checkComponent(parts, i, part); err != nil {
			return "", err
		}
	}
	return name, nil
}
func checkComponent(parts []string, i int, part string) error {
	if part == "" || part == "." || part == ".." {
		return refuse("artifact.path")
	}
	p := strings.ToLower(part)
	if i == 0 && p == ".brine" {
		return refuse("artifact.reserved")
	}
	if p == ".env" || strings.HasPrefix(p, ".env.") {
		return refuse("artifact.environment")
	}
	for _, blocked := range []string{".git", ".npmrc", ".netrc", ".pypirc", ".aws", ".ssh", ".dockercfg", "credentials.json"} {
		if p == blocked {
			return refuse("artifact.credential")
		}
	}
	for _, suffix := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(p, suffix) {
			return refuse("artifact.credential")
		}
	}
	if strings.HasPrefix(p, "id_rsa") || strings.HasPrefix(p, "id_ed25519") {
		return refuse("artifact.credential")
	}
	if i > 0 && strings.EqualFold(parts[i-1], ".docker") && p == "config.json" {
		return refuse("artifact.credential")
	}
	return nil
}
