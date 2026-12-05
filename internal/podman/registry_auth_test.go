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
	c := client(t, r).WithRegistryAuth(func(context.Context) (string, error) { return authFile, nil })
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

func TestRegistryCommandsWithoutStoredLoginStayAnonymous(t *testing.T) {
	r := &recorder{results: []localexec.Result{{}}}
	c := client(t, r).WithRegistryAuth(func(context.Context) (string, error) { return "", nil })
	if err := c.Pull(t.Context(), image(t)); err != nil {
		t.Fatal(err)
	}
	if got := r.commands[0].Args; !reflect.DeepEqual(got, []string{"pull", image(t).String()}) {
		t.Fatalf("argv = %#v", got)
	}
}

// An untrusted or malformed file fails closed before Podman runs.
func TestRegistryCommandsRefuseAnUntrustedCredentialFile(t *testing.T) {
	r := &recorder{results: []localexec.Result{{}}}
	c := client(t, r).WithRegistryAuth(func(context.Context) (string, error) { return "", errors.New("untrusted") })
	if err := c.Pull(t.Context(), image(t)); err == nil {
		t.Fatal("pull ran with an untrusted credential file")
	}
	if len(r.commands) != 0 {
		t.Fatalf("podman ran: %#v", r.commands)
	}
}
