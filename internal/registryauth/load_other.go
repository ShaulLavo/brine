//go:build !linux

package registryauth

import (
	"context"
	"errors"
)

var errUnsupported = errors.New("registryauth: host credentials are Linux-only")

// Load is host-only. Clients never read registry credentials.
func Load(context.Context) (map[string]Credential, error) { return nil, errUnsupported }

// RunnerAuthFile is host-only.
func RunnerAuthFile(uint32) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return "", errUnsupported }
}
