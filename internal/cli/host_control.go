package cli

import (
	"context"
)

type hostControlKey struct{}

type hostControlPorts struct {
	udpHeld func(context.Context, string) (bool, error)
}
