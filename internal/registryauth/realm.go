package registryauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// APIHost is the host that registry API requests for registry go to. Docker
// Hub's names all reach registry-1.docker.io, as in Podman.
func APIHost(registry string) string {
	if CredentialKey(registry) == dockerHub {
		return "registry-1.docker.io"
	}
	return registry
}

// ErrUntrustedRealm is returned for a bearer realm a login must never reach.
var ErrUntrustedRealm = errors.New("registryauth: untrusted registry token service")

// TrustedRealm returns the token service URL of a bearer challenge from
// apiHost's /v2/ ping. The realm must be HTTPS on the registry origin, or
// Docker Hub's fixed token service for Docker Hub, with no userinfo,
// fragment or opaque part.
func TrustedRealm(apiHost string, c Challenge) (*url.URL, error) {
	realm, err := url.Parse(c.Parameters["realm"])
	if err != nil || c.Parameters["realm"] == "" || realm.Scheme != "https" || realm.User != nil || realm.Fragment != "" || realm.Opaque != "" {
		return nil, ErrUntrustedRealm
	}
	dockerToken := apiHost == "registry-1.docker.io" && realm.Host == "auth.docker.io" && realm.Path == "/token" && c.Parameters["service"] == "registry.docker.io"
	if !strings.EqualFold(realm.Host, apiHost) && !dockerToken {
		return nil, ErrUntrustedRealm
	}
	return realm, nil
}

// FirstChallenge pings apiHost's /v2/ and returns the first basic or bearer
// challenge, the one Podman answers for every later request. It is nil when
// the registry asks for none.
func FirstChallenge(ctx context.Context, client *http.Client, apiHost string) (*Challenge, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+apiHost+"/v2/", nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("registryauth: registry request failed")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusUnauthorized {
		return nil, errors.New("registryauth: registry ping failed")
	}
	for _, c := range ParseChallenges(res.Header) {
		if c.Scheme == "basic" || c.Scheme == "bearer" {
			return &c, nil
		}
	}
	return nil, nil
}

// CheckRealm repeats the planning check right before Podman uses a login:
// it pings the registry as Podman will and refuses a bearer realm that
// TrustedRealm refuses. A basic challenge sends the login only to the
// registry origin, which the image names.
func CheckRealm(ctx context.Context, client *http.Client, registry string) error {
	apiHost := APIHost(registry)
	c, err := FirstChallenge(ctx, client, apiHost)
	if err != nil || c == nil || c.Scheme != "bearer" {
		return err
	}
	_, err = TrustedRealm(apiHost, *c)
	return err
}
