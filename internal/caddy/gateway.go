package caddy

import (
	"context"
	"errors"
	"fmt"

	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
)

// GatewayFile sorts before application files and cannot be an application name.
const GatewayFile = "0-brine-gateway.caddy"

const gatewayName spec.Name = "0-brine-gateway"

// #nosec G101 -- Literal runtime placeholder, not a credential.
const gatewayTokenPlaceholder = "{env.BRINE_ACME_DNS_TOKEN}"
const gatewayValidationToken = "BRINE_VALIDATION_ONLY_NOT_A_CREDENTIAL_0000"

type TLSMode string

const DNS01Cloudflare TLSMode = "dns01-cloudflare"

// GatewayHead is routing input from the committed gateway configuration, not
// lifecycle or serving evidence. The caller must bind its rendered bytes to the
// recorded file hash and installed revision. A digest alone cannot reconstruct it.
type GatewayHead struct {
	Zone                 spec.Domain
	ManagePort, ViewPort spec.Port
	TLS                  TLSMode
}

type gatewaySite struct {
	namespace    drop.Namespace
	manage, view spec.Port
}

func NewGatewaySite(p policy.Policy) (Site, error) {
	d, ok := p.Drops()
	if !ok || !d.Enabled {
		return Site{}, errors.New("caddy: enabled drops policy required")
	}
	return CommittedGatewaySite(GatewayHead{Zone: spec.Domain(d.Zone), ManagePort: spec.Port(d.ManagePort), ViewPort: spec.Port(d.ViewPort), TLS: TLSMode(d.TLS)})
}

func CommittedGatewaySite(h GatewayHead) (Site, error) {
	namespace, err := drop.NewNamespace(string(h.Zone), nil)
	if err != nil || h.TLS != DNS01Cloudflare || h.ManagePort < 1024 || h.ViewPort < 1024 || h.ManagePort == h.ViewPort || h.ManagePort == 2019 || h.ViewPort == 2019 {
		return Site{}, errors.New("caddy: invalid committed gateway configuration")
	}
	return Site{name: gatewayName, domains: []spec.Domain{spec.Domain("brine." + namespace.Zone()), spec.Domain("*." + namespace.Zone())}, gateway: &gatewaySite{namespace: namespace, manage: h.ManagePort, view: h.ViewPort}}, nil
}

func renderGateway(g *gatewaySite) []byte {
	var content []byte
	for _, route := range []struct {
		host  string
		port  spec.Port
		limit string
	}{
		{"brine." + g.namespace.Zone(), g.manage, "16KB"},
		{"*." + g.namespace.Zone(), g.view, "1MB"},
	} {
		content = fmt.Appendf(content, "%s {\n\ttls {\n\t\tdns cloudflare %s\n\t}\n\trequest_body {\n\t\tmax_size %s\n\t}\n\treverse_proxy 127.0.0.1:%d\n}\n", route.host, gatewayTokenPlaceholder, route.limit, route.port)
	}
	return content
}

// RemoveGateway is a routing change only. The caller must first complete the
// journaled gateway-disable admission and drain protocol under the host guard.
func RemoveGateway() Change { return Change{name: gatewayName, gatewayRemoval: true} }

// GatewayValidation is created only after whole-candidate route, TLS and
// placeholder checks. It never supplies the service credential or arbitrary env.
type GatewayValidation struct{ candidate string }

func (v GatewayValidation) Candidate() string { return v.candidate }
func (v GatewayValidation) Environment() []string {
	return []string{"BRINE_ACME_DNS_TOKEN=" + gatewayValidationToken}
}

// GatewayValidator runs only caddy validate with this fixed nonsecret value in
// a rebuilt environment. Adaptation and service reload must never receive it.
// The host adapter must provide a narrow localexec path, not extend its general
// environment allowlist. Without that adapter the manager refuses publication.
type GatewayValidator interface {
	ValidateGateway(context.Context, GatewayValidation) error
}

func gatewayIn(sites map[string]Site) *gatewaySite {
	for _, site := range sites {
		if site.gateway != nil {
			return site.gateway
		}
	}
	return nil
}
