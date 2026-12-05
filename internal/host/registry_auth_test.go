package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

const fixturePassword = "fixture-registry-password-7f3a"

// privateRegistry serves one single-platform image that needs a login. It
// answers like the distribution registry with htpasswd (Basic) or like GHCR
// (Bearer with a same-origin token service that wants the login).
type privateRegistry struct {
	t        *testing.T
	scheme   string
	manifest []byte
	config   []byte
	// seen records every Authorization header by request path.
	seen []string
}

func newPrivateRegistry(t *testing.T, scheme string) *privateRegistry {
	config := []byte(`{"os":"linux","architecture":"amd64"}`)
	manifest, _ := json.Marshal(map[string]any{"schemaVersion": 2, "config": map[string]string{"digest": hashBytes(config)}})
	return &privateRegistry{t: t, scheme: scheme, manifest: manifest, config: config}
}

func (p *privateRegistry) login() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("robot:"+fixturePassword))
}

func (p *privateRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	authorization := req.Header.Get("Authorization")
	p.seen = append(p.seen, req.URL.Host+req.URL.Path+" "+authorization)
	if req.URL.Host != "registry.example:5000" {
		p.t.Errorf("request left the registry origin: %s", req.URL)
	}
	if req.URL.Path == "/token" {
		if authorization != p.login() {
			return respond(http.StatusUnauthorized, nil, nil), nil
		}
		return respond(http.StatusOK, []byte(`{"token":"granted"}`), nil), nil
	}
	want := p.login()
	challenge := `Basic realm="Registry Realm"`
	if p.scheme == "bearer" {
		want = "Bearer granted"
		challenge = `Bearer realm="https://registry.example:5000/token",service="fixture"`
	}
	if authorization != want {
		return respond(http.StatusUnauthorized, nil, http.Header{"Www-Authenticate": []string{challenge}}), nil
	}
	if strings.Contains(req.URL.Path, "/blobs/") {
		return respond(http.StatusOK, p.config, nil), nil
	}
	return respond(http.StatusOK, p.manifest, nil), nil
}

func respond(status int, body []byte, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body))), Header: header}
}

func (p *privateRegistry) resolve(creds map[string]registryauth.Credential, loadErr error) (string, error) {
	r := Registry{Transport: p, Credentials: func(context.Context) (map[string]registryauth.Credential, error) { return creds, loadErr }}
	ref := spec.ImageReference("registry.example:5000/team/app@" + hashBytes(p.manifest))
	image, err := r.Resolve(context.Background(), ref, target.Platform{OS: "linux", Arch: "amd64"})
	return image.Digest, err
}

func TestRegistryUsesStoredLoginForPrivateImages(t *testing.T) {
	login := map[string]registryauth.Credential{"registry.example:5000": {Username: "robot", Password: fixturePassword}}
	for _, scheme := range []string{"basic", "bearer"} {
		t.Run(scheme, func(t *testing.T) {
			p := newPrivateRegistry(t, scheme)
			digest, err := p.resolve(login, nil)
			if err != nil || digest != hashBytes(p.manifest) {
				t.Fatalf("resolve = %q, %v; requests %q", digest, err, p.seen)
			}
		})
	}
}

func TestRegistryWithoutLoginNamesRegistryLogin(t *testing.T) {
	other := map[string]registryauth.Credential{"other.example": {Username: "robot", Password: fixturePassword}}
	for _, scheme := range []string{"basic", "bearer"} {
		for name, creds := range map[string]map[string]registryauth.Credential{"none": {}, "other registry": other} {
			t.Run(scheme+"/"+name, func(t *testing.T) {
				p := newPrivateRegistry(t, scheme)
				_, err := p.resolve(creds, nil)
				requireCode(t, err, result.RegistryCredentialsRequired)
				for _, seen := range p.seen {
					if strings.Contains(seen, "Basic ") {
						t.Fatalf("another registry's login was sent: %q", seen)
					}
				}
			})
		}
	}
}

func TestRegistryRejectedLoginIsCredentialsRequired(t *testing.T) {
	wrong := map[string]registryauth.Credential{"registry.example:5000": {Username: "robot", Password: "wrong"}}
	for _, scheme := range []string{"basic", "bearer"} {
		t.Run(scheme, func(t *testing.T) {
			p := newPrivateRegistry(t, scheme)
			_, err := p.resolve(wrong, nil)
			requireCode(t, err, result.RegistryCredentialsRequired)
		})
	}
}

func TestRegistryRefusesUnreadableCredentialFile(t *testing.T) {
	p := newPrivateRegistry(t, "basic")
	_, err := p.resolve(nil, errors.New("untrusted "+fixturePassword))
	requireCode(t, err, result.DependencyMissing)
	if len(p.seen) != 0 {
		t.Fatalf("registry contacted with an unreadable credential file: %q", p.seen)
	}
}

// Docker Hub logins are stored under docker.io, as Podman stores them, while
// requests go to the fixed registry-1.docker.io origin and auth.docker.io.
func TestRegistryDockerHubLoginKey(t *testing.T) {
	config := []byte(`{"os":"linux","architecture":"amd64"}`)
	manifest, _ := json.Marshal(map[string]any{"schemaVersion": 2, "config": map[string]string{"digest": hashBytes(config)}})
	login := "Basic " + base64.StdEncoding.EncodeToString([]byte("robot:"+fixturePassword))
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "auth.docker.io":
			if req.Header.Get("Authorization") != login {
				t.Errorf("token request without the docker.io login")
			}
			return respond(http.StatusOK, []byte(`{"token":"granted"}`), nil), nil
		case req.Header.Get("Authorization") != "Bearer granted":
			return respond(http.StatusUnauthorized, nil, http.Header{"Www-Authenticate": []string{`Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`}}), nil
		case strings.Contains(req.URL.Path, "/blobs/"):
			return respond(http.StatusOK, config, nil), nil
		}
		return respond(http.StatusOK, manifest, nil), nil
	})
	r := Registry{Transport: transport, Credentials: func(context.Context) (map[string]registryauth.Credential, error) {
		return map[string]registryauth.Credential{"docker.io": {Username: "robot", Password: fixturePassword}}, nil
	}}
	if _, err := r.Resolve(context.Background(), spec.ImageReference("docker.io/team/app@"+hashBytes(manifest)), target.Platform{OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
}

func requireCode(t *testing.T, err error, code result.Code) {
	t.Helper()
	var coded *result.Error
	if !errors.As(err, &coded) || coded.Code() != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
	if strings.Contains(err.Error(), fixturePassword) {
		t.Fatal("error text contains the registry password")
	}
}
