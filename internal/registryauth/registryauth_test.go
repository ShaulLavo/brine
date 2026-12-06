package registryauth

import (
	"strings"
	"testing"
)

func TestEncodeParseRoundTrip(t *testing.T) {
	creds := map[string]Credential{
		"ghcr.io":                  {Username: "robot", Password: "ghp_secret"},
		"smoke-registry.test:5000": {Username: "smoke", Password: "p@ss word:with colon"},
	}
	raw, err := Encode(creds)
	if err != nil {
		t.Fatal(err)
	}
	// Podman's auth file: one base64 user:password per registry.
	if !strings.Contains(string(raw), `"auths"`) || !strings.Contains(string(raw), `"auth": "cm9ib3Q6Z2hwX3NlY3JldA=="`) {
		t.Fatalf("not Podman's auth format:\n%s", raw)
	}
	again, err := Encode(creds)
	if err != nil || string(again) != string(raw) {
		t.Fatal("equal logins encode to different bytes")
	}
	parsed, err := Parse(raw)
	if err != nil || len(parsed) != 2 || parsed["smoke-registry.test:5000"] != creds["smoke-registry.test:5000"] {
		t.Fatalf("parse = %#v, %v", parsed, err)
	}
}

func TestParseRefusesWhatBrineDoesNotWrite(t *testing.T) {
	for name, raw := range map[string]string{ // #nosec G101 -- Malformed fake auth files the parser must refuse.
		"empty":            ``,
		"no auths":         `{}`,
		"null auths":       `{"auths":null}`,
		"extra top-level":  `{"auths":{},"credHelpers":{"ghcr.io":"pass"}}`,
		"identity token":   `{"auths":{"ghcr.io":{"auth":"cm9ib3Q6eA==","identitytoken":"x"}}}`,
		"namespaced key":   `{"auths":{"ghcr.io/team":{"auth":"cm9ib3Q6eA=="}}}`,
		"scheme key":       `{"auths":{"https://index.docker.io/v1/":{"auth":"cm9ib3Q6eA=="}}}`,
		"docker alias":     `{"auths":{"index.docker.io":{"auth":"cm9ib3Q6eA=="}}}`,
		"bad base64":       `{"auths":{"ghcr.io":{"auth":"%%%"}}}`,
		"no colon":         `{"auths":{"ghcr.io":{"auth":"cm9ib3Q="}}}`,
		"empty password":   `{"auths":{"ghcr.io":{"auth":"cm9ib3Q6"}}}`,
		"trailing content": `{"auths":{}} {}`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if creds, err := Parse([]byte(`{"auths":{}}`)); err != nil || len(creds) != 0 {
		t.Fatalf("empty auths = %v, %v", creds, err)
	}
}

func TestValidRegistryAndCredential(t *testing.T) {
	for _, ok := range []string{"ghcr.io", "docker.io", "registry.example:5000", "localhost:5000", "10.0.2.2:5000"} {
		if !ValidRegistry(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"index.docker.io", "registry-1.docker.io", "", "GHCR.io", "ghcr.io/team", "https://ghcr.io", "ghcr.io:", "ghcr.io:0", "-x.io", "ghcr.io:123456", "a b"} {
		if ValidRegistry(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, bad := range []Credential{
		{Username: "", Password: "x"},
		{Username: "a:b", Password: "x"},
		{Username: "a", Password: ""},
		{Username: "a", Password: "line\nbreak"},
		{Username: "a", Password: strings.Repeat("x", PasswordLimit+1)},
	} {
		if bad.Valid() {
			t.Errorf("%q accepted", bad.Username)
		}
	}
}

// Podman treats Docker Hub's three names as one registry, so they share the
// docker.io login and only docker.io can be stored.
func TestCredentialKeyFoldsDockerHubAliases(t *testing.T) {
	for registry, want := range map[string]string{
		"docker.io": "docker.io", "index.docker.io": "docker.io", "registry-1.docker.io": "docker.io",
		"ghcr.io": "ghcr.io", "registry.example:5000": "registry.example:5000",
	} {
		if got := CredentialKey(registry); got != want {
			t.Errorf("CredentialKey(%q) = %q, want %q", registry, got, want)
		}
	}
}
