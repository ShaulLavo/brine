package caddy

import (
	"context"
	"errors"
	"time"
)

// Adapt first so no token-shaped value is supplied until the complete candidate
// has the exact approved provider field and no other environment placeholders.
func (m *Manager) validateGatewayCandidate(ctx context.Context, candidate string, next, previous map[string]Site, timeout time.Duration, afterValidate func() error) error {
	adaptCtx, cancel := context.WithTimeout(ctx, timeout)
	raw, err := m.validator.Adapt(adaptCtx, candidate)
	err = errors.Join(err, adaptCtx.Err())
	cancel()
	if err != nil {
		return err
	}
	if err = checkAdapted(raw, next, previous); err != nil {
		return err
	}
	validateCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if gatewayIn(next) == nil {
		err = m.validator.Validate(validateCtx, candidate)
	} else {
		err = m.validateGateway(validateCtx, candidate)
	}
	if err = errors.Join(err, validateCtx.Err()); err != nil {
		return err
	}
	if afterValidate != nil {
		return afterValidate()
	}
	return nil
}

func (m *Manager) validateGateway(ctx context.Context, candidate string) error {
	validator, ok := m.validator.(GatewayValidator)
	if !ok {
		return errors.New("caddy: gateway validation adapter unavailable")
	}
	return validator.ValidateGateway(ctx, GatewayValidation{candidate: candidate})
}
