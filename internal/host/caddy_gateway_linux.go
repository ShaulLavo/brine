//go:build linux

package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/caddy"
)

func (v caddyValidator) ValidateGateway(ctx context.Context, request caddy.GatewayValidation) error {
	return v.session.ValidateGateway(ctx, request)
}

var _ caddy.GatewayValidator = caddyValidator{}
