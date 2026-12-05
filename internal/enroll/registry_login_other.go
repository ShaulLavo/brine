//go:build !linux

package enroll

import (
	"context"

	"github.com/ShaulLavo/brine/internal/result"
)

func RegistryLoginHostOperation(context.Context, RegistryLoginRequest) (RegistryLoginResponse, error) {
	return RegistryLoginResponse{}, result.New(result.PolicyRefused, nil)
}
