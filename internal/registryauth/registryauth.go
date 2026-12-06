// Package registryauth owns the host's one registry credential file. The
// planning resolver, the runner's Podman pull and Podman's manifest inspection
// all read this file and no other credential source. Root writes it with
// `brine host registry-login`; the runner can read it but not change it.
package registryauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Path is root-owned, group-readable by the runner (mode 0640) and lives in
// the enrollment-owned /etc/brine directory. Its format is Podman's auth file.
const Path = "/etc/brine/registry-auth.json"

// Mode is the only permission set readers accept.
const Mode = 0o640

// FileLimit bounds the whole file; PasswordLimit bounds one stored secret.
const (
	FileLimit     = 64 << 10
	UsernameLimit = 256
	PasswordLimit = 8 << 10
)

// ErrInvalid reports a malformed credential file, registry or credential.
var ErrInvalid = errors.New("registryauth: invalid registry credentials")

// Credential is one registry login. Password is the secret.
type Credential struct {
	Username string
	Password string
}

var registryPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*(?::[1-9][0-9]{0,4})?$`)

// ValidRegistry accepts an exact registry host with an optional port, as it
// appears before the first slash of an image reference. Paths and schemes are
// refused, so one credential covers exactly one registry origin. Docker Hub
// has one name, docker.io: its aliases are refused so a login is never stored
// twice under names Podman treats as one.
func ValidRegistry(registry string) bool {
	return len(registry) <= 255 && registryPattern.MatchString(registry) && CredentialKey(registry) == registry
}

const dockerHub = "docker.io"

// CredentialKey maps an image's registry to the key its login is stored
// under. Podman (containers/image pkg/docker/config normalizeRegistry) treats
// docker.io, index.docker.io and registry-1.docker.io as one registry, so
// they share the docker.io login.
func CredentialKey(registry string) string {
	switch registry {
	case "index.docker.io", "registry-1.docker.io":
		return dockerHub
	}
	return registry
}

// Valid checks a credential before it is stored or used. Basic auth joins
// username and password with a colon, so the username cannot contain one.
func (c Credential) Valid() bool {
	return c.Username != "" && len(c.Username) <= UsernameLimit && !strings.ContainsRune(c.Username, ':') && printable(c.Username) &&
		c.Password != "" && len(c.Password) <= PasswordLimit && printable(c.Password)
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// BasicAuthorization returns the HTTP Authorization header value.
func (c Credential) BasicAuthorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Username+":"+c.Password))
}

type file struct {
	Auths map[string]entry `json:"auths"`
}

type entry struct {
	Auth string `json:"auth"`
}

// Parse decodes the subset of Podman's auth file that Brine writes: one
// `auth` field per exact registry host. Anything else is refused rather than
// half-understood, so the resolver and Podman always read the same logins.
func Parse(raw []byte) (map[string]Credential, error) {
	if len(raw) > FileLimit {
		return nil, ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var f file
	if err := decoder.Decode(&f); err != nil || decoder.More() || f.Auths == nil {
		return nil, ErrInvalid
	}
	out := make(map[string]Credential, len(f.Auths))
	for registry, e := range f.Auths {
		decoded, err := base64.StdEncoding.DecodeString(e.Auth)
		if err != nil || !ValidRegistry(registry) {
			return nil, ErrInvalid
		}
		username, password, _ := strings.Cut(string(decoded), ":")
		clear(decoded)
		credential := Credential{Username: username, Password: password}
		if !credential.Valid() {
			return nil, ErrInvalid
		}
		out[registry] = credential
	}
	return out, nil
}

// Encode writes the Podman auth file for creds. encoding/json sorts map keys,
// so equal logins always encode to equal bytes.
func Encode(creds map[string]Credential) ([]byte, error) {
	f := file{Auths: make(map[string]entry, len(creds))}
	for registry, credential := range creds {
		if !ValidRegistry(registry) || !credential.Valid() {
			return nil, ErrInvalid
		}
		f.Auths[registry] = entry{Auth: base64.StdEncoding.EncodeToString([]byte(credential.Username + ":" + credential.Password))}
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if len(raw) > FileLimit {
		return nil, ErrInvalid
	}
	return raw, nil
}
