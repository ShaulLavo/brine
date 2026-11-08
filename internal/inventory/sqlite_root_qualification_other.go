//go:build !linux

package inventory

import (
	"context"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
)

const MappingProbeImage = data.MappingProbeImage

func ProbeDataMapping(context.Context, localexec.Runner, data.RootEvidence, data.RuntimeIdentity) (data.MappingEvidence, error) {
	return data.MappingEvidence{}, data.ErrInvalid
}
