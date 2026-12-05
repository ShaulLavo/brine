package host

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

// Registry verifies raw registry bytes. Podman's formatted manifest inspection
// cannot prove a content digest. No image is pulled while planning.
type Registry struct {
	Transport http.RoundTripper
	// Credentials returns the host's registry logins by exact registry host.
	// Nil reads registryauth.Path, the file Podman's pull also uses.
	Credentials func(context.Context) (map[string]registryauth.Credential, error)
}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// registryAuth carries one resolution's login and the Authorization header
// earned with it from the registry's /v2/ challenge. The header is reused for
// every fetch of the same image, as Podman reuses its ping's challenge.
type registryAuth struct {
	host, repository string
	credential       *registryauth.Credential
	header           string
}

func (r Registry) Resolve(ctx context.Context, ref spec.ImageReference, platform target.Platform) (plan.Image, error) {
	var out plan.Image
	pin, err := podman.ParseImage(string(ref))
	if err != nil {
		return out, err
	}
	name, digest, _ := strings.Cut(pin.String(), "@")
	host, repository, _ := strings.Cut(name, "/")
	// A tag accompanying the immutable pin does not enter the registry API path.
	repository = strings.Split(repository, ":")[0]
	credential, err := r.credential(ctx, registryauth.CredentialKey(host))
	if err != nil {
		return out, err
	}
	// index.docker.io is Docker Hub's legacy name; image references normalize
	// it to docker.io, as Podman does.
	if host == "docker.io" || host == "index.docker.io" {
		host = "registry-1.docker.io"
		if !strings.Contains(repository, "/") {
			repository = "library/" + repository
		}
	}
	if platform.OS != "linux" || (platform.Arch != "amd64" && platform.Arch != "arm64") {
		return out, errors.New("host: unsupported image platform")
	}
	transport := r.Transport
	if transport == nil {
		transport = &http.Transport{Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, DisableKeepAlives: true}
	}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: registryRedirect}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	base := "https://" + host + "/v2/" + repository
	auth := &registryAuth{host: host, repository: repository, credential: credential}
	if err = auth.ping(ctx, client); err != nil {
		return out, err
	}
	fetch := func(kind, digest string) ([]byte, error) {
		return registryFetch(ctx, client, base+"/"+kind+"/"+digest, digest, auth)
	}
	raw, err := fetch("manifests", digest)
	if err != nil {
		return out, err
	}
	var manifest struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS      string `json:"os"`
				Arch    string `json:"architecture"`
				Variant string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 {
		return out, errors.New("host: invalid registry manifest")
	}
	selected := digest
	if len(manifest.Manifests) > 0 {
		selected = ""
		for _, m := range manifest.Manifests {
			if m.Platform.OS == platform.OS && m.Platform.Arch == platform.Arch && (m.Platform.Variant == "" || platform.Arch == "arm64" && m.Platform.Variant == "v8") {
				if selected != "" {
					return out, errors.New("host: ambiguous image platform")
				}
				selected = m.Digest
			}
		}
		if !digestPattern.MatchString(selected) {
			return out, errors.New("host: image platform missing")
		}
		raw, err = fetch("manifests", selected)
		if err != nil {
			return out, err
		}
		manifest.Manifests = nil
		manifest.Config.Digest = ""
		if json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 || len(manifest.Manifests) > 0 {
			return out, errors.New("host: invalid selected manifest")
		}
	}
	if !digestPattern.MatchString(manifest.Config.Digest) {
		return out, errors.New("host: image config missing")
	}
	raw, err = fetch("blobs", manifest.Config.Digest)
	if err != nil {
		return out, err
	}
	var config struct {
		OS      string `json:"os"`
		Arch    string `json:"architecture"`
		Variant string `json:"variant"`
	}
	if json.Unmarshal(raw, &config) != nil || config.OS != platform.OS || config.Arch != platform.Arch || config.Variant != "" && !(platform.Arch == "arm64" && config.Variant == "v8") {
		return out, errors.New("host: image platform mismatch")
	}
	return plan.Image{Digest: digest, Platform: platform, ManifestDigest: target.Known(selected)}, nil
}

func (r Registry) credential(ctx context.Context, registry string) (*registryauth.Credential, error) {
	load := r.Credentials
	if load == nil {
		load = registryauth.Load
	}
	creds, err := load(ctx)
	if err != nil {
		return nil, result.New(result.DependencyMissing, err)
	}
	credential, ok := creds[registry]
	if !ok {
		return nil, nil
	}
	return &credential, nil
}

// errCredentialsRequired is returned when a registry refuses anonymous access
// or the stored login. The fixed message names brine registry-login.
func errCredentialsRequired() error { return result.New(result.RegistryCredentialsRequired, nil) }

func registryFetch(ctx context.Context, client *http.Client, endpoint, digest string, auth *registryAuth) ([]byte, error) {
	if !digestPattern.MatchString(digest) {
		return nil, errors.New("host: invalid registry digest")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	if auth.header != "" {
		req.Header.Set("Authorization", auth.header)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("host: registry request failed")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, errCredentialsRequired()
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, (4<<20)+1))
	if readErr != nil || res.StatusCode != http.StatusOK || len(raw) > 4<<20 || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != digest {
		return nil, errors.New("host: registry digest verification failed")
	}
	return raw, nil
}

// ping reads the registry's /v2/ challenge and earns the Authorization header
// the same way the runner's Podman does: Podman pings /v2/ and answers the
// first basic or bearer challenge of that ping for every later request,
// sending the stored login with it. The resolver takes the same challenge and
// refuses a bearer realm it would not trust, so a plan that passes never lets
// the pull send the login anywhere else.
func (a *registryAuth) ping(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+a.host+"/v2/", nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("host: registry request failed")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusUnauthorized {
		return errors.New("host: registry ping failed")
	}
	for _, c := range parseAuthHeader(res.Header) {
		switch c.Scheme {
		case "basic":
			// Basic goes to the registry origin itself, which the image names.
			if a.credential != nil {
				a.header = a.credential.BasicAuthorization()
			}
			return nil
		case "bearer":
			token, err := registryToken(ctx, client, c, a)
			if err != nil {
				return err
			}
			a.header = "Bearer " + token
			return nil
		}
	}
	return nil
}

func registryRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) > 3 || req.URL.Scheme != "https" || req.URL.User != nil {
		return http.ErrUseLastResponse
	}
	original := via[0]
	// Registry endpoints are /v2/<repository>/<operation>/<reference>;
	// a repository segment named "blobs" does not make a manifest a blob.
	segments := strings.Split(original.URL.Path, "/")
	if !strings.HasPrefix(original.URL.Path, "/v2/") || len(segments) < 5 || segments[len(segments)-2] != "blobs" || segments[len(segments)-1] == "" {
		return http.ErrUseLastResponse
	}
	if req.URL.Host != original.URL.Host {
		githubCDN := original.URL.Host == "ghcr.io" && req.URL.Host == "pkg-containers.githubusercontent.com"
		dockerCDN := original.URL.Host == "registry-1.docker.io" && (req.URL.Host == "production.cloudfront.docker.com" || req.URL.Host == "production.cloudflare.docker.com")
		if !githubCDN && !dockerCDN {
			return http.ErrUseLastResponse
		}
		req.Header.Del("Authorization")
	}
	return nil
}

// registryToken fetches a pull token from a bearer challenge's realm. The
// realm must be HTTPS on the registry origin, or Docker Hub's fixed token
// service for Docker Hub. Anything else is refused before any request, with
// or without a stored login.
func registryToken(ctx context.Context, client *http.Client, c challenge, auth *registryAuth) (string, error) {
	host, repository := auth.host, auth.repository
	realm, err := url.Parse(c.Parameters["realm"])
	if err != nil || c.Parameters["realm"] == "" || realm.Scheme != "https" || realm.User != nil || realm.Fragment != "" || realm.Opaque != "" {
		return "", errors.New("host: untrusted registry token service")
	}
	service := c.Parameters["service"]
	dockerToken := host == "registry-1.docker.io" && realm.Host == "auth.docker.io" && realm.Path == "/token" && service == "registry.docker.io"
	if !strings.EqualFold(realm.Host, host) && !dockerToken {
		return "", errors.New("host: untrusted registry token service")
	}
	q := realm.Query()
	if service != "" {
		q.Set("service", service)
	}
	q.Set("scope", "repository:"+repository+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	if auth.credential != nil {
		req.Header.Set("Authorization", auth.credential.BasicAuthorization())
	}
	res, err := client.Do(req)
	if err != nil {
		return "", errors.New("host: registry token request failed")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", errCredentialsRequired()
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (64<<10)+1))
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err != nil || res.StatusCode != http.StatusOK || len(raw) > 64<<10 || json.Unmarshal(raw, &t) != nil {
		return "", errors.New("host: registry token invalid")
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" || len(t.Token) > 32<<10 || strings.ContainsAny(t.Token, "\r\n") {
		return "", errors.New("host: registry token invalid")
	}
	return t.Token, nil
}
