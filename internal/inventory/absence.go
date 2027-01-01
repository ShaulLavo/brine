package inventory

import (
	"context"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/target"
)

const containerInventoryFormat = `{"name":{{json .Names}},"unit":{{json (.Label "PODMAN_SYSTEMD_UNIT")}}}`

func (c Collector) absence(ctx context.Context, s *target.Snapshot, req collectionRequest, artifacts *appArtifacts, control *target.ControlInventory, udpPorts target.Observation[[]target.Port]) {
	if udpPorts.Status != target.KnownStatus || !artifacts.runner || s.Apps.Status != target.KnownStatus || s.Generation.Status != target.KnownStatus || s.UsedPorts.Status != target.KnownStatus || s.PortOwners.Status != target.KnownStatus {
		return
	}
	if control == nil && *s.Generation.Value != 0 {
		return
	}
	states := map[string]target.ControlApp{}
	if control != nil {
		for _, app := range control.Apps {
			states[app.Name] = app
		}
	}
	candidates := []int{}
	for i, app := range *s.Apps.Value {
		if req.mode == collectStatus && app.Name != req.app {
			continue
		}
		state, recorded := states[app.Name]
		retired := recorded && state.Status == target.Absent && (control.Target != nil || state.NeverReleased)
		if app.UnitsAbsent() && (!recorded || retired) {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return
	}
	listing := c.ensureContainerListing(ctx, artifacts)
	if !listing.valid {
		return
	}
	for _, i := range candidates {
		app := &(*s.Apps.Value)[i]
		prefixedOwned := artifacts.ownsPrefixed(app.Name)
		if listing.hasApp(app.Name, prefixedOwned) {
			continue
		}
		state := states[app.Name]
		state.Name = app.Name
		if !listenersAbsent(*s, state, *udpPorts.Value, prefixedOwned) {
			continue
		}
		app.Image = absent[target.Image]()
		app.AllocatedHostPort = absent[target.Port]()
	}
}

func listenersAbsent(s target.Snapshot, app target.ControlApp, udpPorts []target.Port, prefixedOwned bool) bool {
	if !retiredUDPAbsent(s, app) {
		return false
	}
	for _, owner := range *s.PortOwners.Value {
		if prefixedOwned && owner.App == "brine-"+app.Name {
			continue
		}
		if owner.App == app.Name || app.Name != "" && (owner.Unit == app.Name+".service" || owner.Unit == "brine-"+app.Name+".service") {
			return false
		}
	}
	for _, port := range app.RetiredPorts {
		for _, udpPort := range udpPorts {
			if udpPort == port {
				return false
			}
		}
		for _, used := range *s.UsedPorts.Value {
			if used != port {
				continue
			}
			owned := false
			for _, owner := range *s.PortOwners.Value {
				if owner.Port == port {
					if owner.App == "" || owner.App == app.Name {
						return false
					}
					owned = true
				}
			}
			if !owned {
				return false
			}
		}
	}
	return true
}

func retiredUDPAbsent(s target.Snapshot, app target.ControlApp) bool {
	if app.RetiredUDP == nil {
		return true
	}
	if app.RetiredUDP.Value == nil || app.RetiredUDP.Status != target.KnownStatus {
		return false
	}
	if len(*app.RetiredUDP.Value) == 0 {
		return true
	}
	if s.UDPSockets.Value == nil || s.UDPSockets.Status != target.KnownStatus {
		return false
	}
	for _, e := range *app.RetiredUDP.Value {
		endpoint := plan.UDPEndpoint{Family: e.Family, BindAddress: e.BindAddress, HostPort: e.HostPort}
		if !retiredUDPEndpointAbsent(s, endpoint) {
			return false
		}
	}
	return true
}

func retiredUDPEndpointAbsent(s target.Snapshot, endpoint plan.UDPEndpoint) bool {
	count := 0
	explained := true
	for _, socket := range *s.UDPSockets.Value {
		if !endpoint.Overlaps(socket.Address, socket.Port) {
			continue
		}
		count++
		explained = explained && socket.App != "" && socket.Address == endpoint.BindAddress
	}
	return count == 0 || count == 1 && explained
}
