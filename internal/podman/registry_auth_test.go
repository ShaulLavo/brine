package podman

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/localexec"
)

const authFile = "/etc/brine/registry-auth.json"

// Pull and manifest inspection reach the registry, so both read the one
// credential file; local image lookups never do.
func TestRegistryCommandsUseTheCredentialFile(t *testing.T) {
	r := &recorder{results: []localexec.Result{{}, {}, {Stdout: fixture(t, "image-inspect.json")}, {Stdout: fixture(t, "manifest-inspect.json")}, {Stdout: fixture(t, "platform-image-inspect.json")}}}
	c := client(t, r)
	if err := c.Pull(t.Context(), image(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(t.Context(), image(t)); err != nil {
		t.Fatal(err)
	}
	ref := image(t).String()
	want := [][]string{
		{"pull", "--authfile", authFile, ref},
		{"image", "exists", ref},
		{"image", "inspect", ref},
		{"manifest", "inspect", "--authfile", authFile, ref},
		{"image", "inspect", "registry.example/app@sha256:" + strings.Repeat("b", 64)},
	}
	for i, command := range r.commands {
		if !reflect.DeepEqual(command.Args, want[i]) {
			t.Fatalf("argv %d = %#v, want %#v", i, command.Args, want[i])
		}
	}
}

// Podman always gets an explicit auth file. Without one it would read its
// runtime auth file or ~/.docker/config.json, which the resolver never sees,
// so a client without registry auth wiring, or a wiring that names no file,
// refuses before Podman runs.
func TestRegistryCommandsNeverFallBackToPodmanDefaults(t *testing.T) {
	for name, wire := range map[string]func(*Client) *Client{
		"no wiring": func(c *Client) *Client { return c.WithRegistryAuth(nil) },
		"empty path": func(c *Client) *Client {
			return c.WithRegistryAuth(func(context.Context, string) (string, error) { return "", nil })
		},
		"untrusted": func(c *Client) *Client {
			return c.WithRegistryAuth(func(context.Context, string) (string, error) { return "", errors.New("untrusted") })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{results: []localexec.Result{{}, {}, {Stdout: fixture(t, "image-inspect.json")}}}
			c := wire(client(t, r))
			if err := c.Pull(t.Context(), image(t)); err == nil {
				t.Fatal("pull ran without an explicit auth file")
			}
			if _, err := c.Inspect(t.Context(), image(t)); err == nil {
				t.Fatal("manifest inspect ran without an explicit auth file")
			}
			for _, command := range r.commands {
				if command.Args[0] == "pull" || command.Args[0] == "manifest" {
					t.Fatalf("podman reached the registry: %#v", command.Args)
				}
			}
		})
	}
}

// The auth file source gets the exact image Podman is about to fetch, so it
// can check that image's registry before Podman runs.
func TestRegistryAuthSeesTheImage(t *testing.T) {
	var asked []string
	r := &recorder{results: []localexec.Result{{}}}
	c := client(t, r).WithRegistryAuth(func(_ context.Context, reference string) (string, error) {
		asked = append(asked, reference)
		return authFile, nil
	})
	if err := c.Pull(t.Context(), image(t)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(asked, []string{image(t).String()}) {
		t.Fatalf("auth file asked for %q", asked)
	}
}
