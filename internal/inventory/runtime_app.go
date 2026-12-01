package inventory

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	maxBatchCount     = 32
	maxBatchArgBytes  = 4 << 10
	systemdBatchLimit = 32 << 10
)

type unitActivity struct {
	active  target.Observation[bool]
	stopped bool
}

func containerStem(units []target.Unit) (string, bool) {
	stem := ""
	for _, unit := range units {
		if !strings.HasSuffix(unit.Name, ".container") {
			continue
		}
		if stem != "" {
			return "", false
		}
		stem = strings.TrimSuffix(unit.Name, ".container")
	}
	return stem, stem != ""
}

func (c Collector) enrichRuntime(ctx context.Context, s *target.Snapshot, req collectionRequest, artifacts *appArtifacts, control *target.ControlInventory, raw rawListeners) {
	if !artifacts.runner || s.Apps.Status != target.KnownStatus || s.Apps.Value == nil {
		return
	}
	if req.mode == collectStatus {
		if _, ok := artifacts.stems[req.app]; ok {
			c.enrichAppSet(ctx, s, []string{req.app}, req.app, artifacts)
		}
		deps := c.statusDependencyApps(ctx, req.app, *s, *artifacts, control, raw)
		if len(deps) > 0 {
			c.enrichAppSet(ctx, s, deps, "", artifacts)
		}
		return
	}
	names := make([]string, 0, len(artifacts.stems))
	for name := range artifacts.stems {
		names = append(names, name)
	}
	slices.Sort(names)
	critical := ""
	if req.mode == collectPlan {
		critical = req.app
	}
	c.enrichAppSet(ctx, s, names, critical, artifacts)
}

func (c Collector) enrichAppSet(ctx context.Context, s *target.Snapshot, appNames []string, criticalApp string, artifacts *appArtifacts) {
	if len(appNames) == 0 || s.Apps.Value == nil {
		return
	}
	appIndex := make(map[string]*target.App, len(*s.Apps.Value))
	for i := range *s.Apps.Value {
		a := &(*s.Apps.Value)[i]
		appIndex[a.Name] = a
	}
	stems := make([]string, 0, len(appNames))
	for _, name := range appNames {
		if stem, ok := artifacts.stems[name]; ok {
			stems = append(stems, stem)
		}
	}
	if len(stems) == 0 {
		return
	}
	criticalStem := artifacts.stems[criticalApp]
	activities := c.querySystemdBatches(ctx, stems, criticalStem)
	for _, name := range appNames {
		stem, ok := artifacts.stems[name]
		app := appIndex[name]
		if !ok || app == nil {
			continue
		}
		state, known := activities[stem]
		if !known {
			state = unitActivity{active: unknown[bool]()}
		}
		active := state.active
		app.UnitActive = &active
		artifacts.inactive[name] = state.stopped
	}
	listing := c.ensureContainerListing(ctx, artifacts)
	inspectStems := make([]string, 0, len(appNames))
	for _, name := range appNames {
		stem, ok := artifacts.stems[name]
		app := appIndex[name]
		if !ok || app == nil {
			continue
		}
		stopped := artifacts.inactive[name]
		if listing.valid {
			if stopped && !listing.hasApp(name) {
				app.UDPPublication = absent[target.UDPPublication]()
				continue
			}
			if !stopped && !listing.hasContainer("systemd-"+stem) {
				continue
			}
		}
		inspectStems = append(inspectStems, stem)
	}
	outcomes := c.queryInspectBatches(ctx, inspectStems, criticalStem)
	for _, name := range appNames {
		stem, ok := artifacts.stems[name]
		app := appIndex[name]
		if !ok || app == nil {
			continue
		}
		outcome, inspected := outcomes[stem]
		if !inspected {
			continue
		}
		applyPublicationOutcome(app, outcome, artifacts.inactive[name], listing, artifacts.publications)
	}
}

func applyPublicationOutcome(app *target.App, outcome inspectOutcome, stopped bool, listing containerListing, publications map[string]publication) {
	measured := outcome.pub
	if stopped && (measured.Status == target.Absent || outcome.failed && !outcome.outputLimited && listing.valid && !listing.hasApp(app.Name)) {
		app.UDPPublication = absent[target.UDPPublication]()
	}
	if measured.Status != target.KnownStatus || stopped {
		return
	}
	publications[app.Name] = *measured.Value
	app.AllocatedHostPort = target.Known(measured.Value.Host)
	app.UDPPublication = absent[target.UDPPublication]()
	if measured.Value.hasUDP() {
		app.UDPPublication = target.Known(measured.Value.udpPublication())
	}
}

func buildBatches(items []string, critical string) [][]string {
	sorted := slices.Clone(items)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if critical == "" || !slices.Contains(sorted, critical) {
		return batchStrings(sorted, maxBatchCount, maxBatchArgBytes)
	}
	rest := make([]string, 0, len(sorted)-1)
	for _, item := range sorted {
		if item != critical {
			rest = append(rest, item)
		}
	}
	chunks := [][]string{{critical}}
	return append(chunks, batchStrings(rest, maxBatchCount, maxBatchArgBytes)...)
}

func batchStrings(items []string, maxCount, maxArgBytes int) [][]string {
	if len(items) == 0 {
		return nil
	}
	var chunks [][]string
	var current []string
	bytes := 0
	for _, item := range items {
		cost := len(item) + 1
		if len(current) > 0 && (len(current) >= maxCount || bytes+cost > maxArgBytes) {
			chunks = append(chunks, current)
			current = nil
			bytes = 0
		}
		current = append(current, item)
		bytes += cost
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

func batchLimit(count, singleLimit, maxLimit int) int {
	if count <= 1 {
		return singleLimit
	}
	limit := count * singleLimit
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

func (c Collector) querySystemdBatches(ctx context.Context, stems []string, criticalStem string) map[string]unitActivity {
	results := make(map[string]unitActivity, len(stems))
	for _, chunk := range buildBatches(stems, criticalStem) {
		if ctx.Err() != nil {
			break
		}
		units := make([]string, len(chunk))
		stemByUnit := make(map[string]string, len(chunk))
		for i, stem := range chunk {
			unit := stem + ".service"
			units[i] = unit
			stemByUnit[unit] = stem
		}
		args := append([]string{"--user", "show", "--property=Id,ActiveState", "--"}, units...)
		limit := batchLimit(len(units), scalarOutputLimit, systemdBatchLimit)
		out, err := c.probe(ctx, limit, "systemctl", args...)
		if err != nil {
			continue
		}
		parsed, ok := parseSystemdBatch(out, stemByUnit)
		if !ok {
			continue
		}
		for stem, activity := range parsed {
			results[stem] = activity
		}
	}
	return results
}

func parseSystemdBatch(out string, stemByUnit map[string]string) (map[string]unitActivity, bool) {
	if strings.TrimSpace(out) == "" {
		return map[string]unitActivity{}, true
	}
	results := make(map[string]unitActivity, len(stemByUnit))
	blocks := splitBlankLineBlocks(out)
	for _, block := range blocks {
		id, state, ok := parseSystemdBlock(block)
		if !ok {
			return nil, false
		}
		stem, expected := stemByUnit[id]
		if !expected {
			return nil, false
		}
		if _, duplicate := results[stem]; duplicate {
			return nil, false
		}
		results[stem] = classifySystemdState(state)
	}
	return results, true
}

func splitBlankLineBlocks(out string) [][]string {
	var blocks [][]string
	var current []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			if len(current) > 0 {
				blocks = append(blocks, current)
				current = nil
			}
			continue
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		blocks = append(blocks, current)
	}
	return blocks
}

func parseSystemdBlock(lines []string) (string, string, bool) {
	id, state := "", ""
	hasID, hasState := false, false
	for _, line := range lines {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return "", "", false
		}
		switch key {
		case "Id":
			if hasID || value == "" {
				return "", "", false
			}
			id, hasID = value, true
		case "ActiveState":
			if hasState || value == "" {
				return "", "", false
			}
			state, hasState = value, true
		default:
			return "", "", false
		}
	}
	return id, state, hasID && hasState
}

func classifySystemdState(state string) unitActivity {
	switch state {
	case "active", "reloading", "refreshing":
		return unitActivity{active: target.Known(true)}
	case "inactive":
		return unitActivity{active: target.Known(false), stopped: true}
	case "failed", "activating", "deactivating", "maintenance":
		return unitActivity{active: target.Known(false)}
	default:
		return unitActivity{active: unknown[bool]()}
	}
}

func (c Collector) statusDependencyApps(ctx context.Context, selected string, s target.Snapshot, artifacts appArtifacts, control *target.ControlInventory, raw rawListeners) []string {
	if !raw.ok || s.Apps.Value == nil {
		return nil
	}
	retiredPorts, retiredUDP, absenceCandidate := statusRetiredScope(selected, *s.Apps.Value, control)
	udpScope := statusUDPScope(selected, artifacts, control)
	if !absenceCandidate && len(udpScope) == 0 {
		return nil
	}
	deps := map[string]bool{}
	appByUnit := map[string]string{}
	for name, stem := range artifacts.stems {
		if name == selected {
			continue
		}
		appByUnit[stem+".service"] = name
		pinned, ok := pinnedListenerPort(string(artifacts.containers[stem+".container"]))
		if !ok {
			continue
		}
		if absenceCandidate && slices.Contains(retiredPorts, pinned.Host) {
			deps[name] = true
		}
		if pinned.hasUDP() && (udpScopeOverlaps(retiredUDP, pinned.UDPAddress, pinned.UDPHost) || udpScopeOverlaps(udpScope, pinned.UDPAddress, pinned.UDPHost)) {
			deps[name] = true
		}
	}
	if absenceCandidate && len(retiredPorts) > 0 {
		c.addLineUnitDependencies(ctx, raw.tcpLines, func(line listenerLine) bool {
			return slices.Contains(retiredPorts, line.Port)
		}, appByUnit, deps)
	}
	if len(udpScope) > 0 && !raw.udpParseFailed {
		c.addUDPLineUnitDependencies(ctx, raw.udpSockets, udpScope, appByUnit, deps)
	}
	out := make([]string, 0, len(deps))
	for name := range deps {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (c Collector) addLineUnitDependencies(ctx context.Context, lines []listenerLine, match func(listenerLine) bool, appByUnit map[string]string, deps map[string]bool) {
	for _, line := range lines {
		if !match(line) {
			continue
		}
		for _, proc := range processPattern.FindAllStringSubmatch(line.Text, -1) {
			data, err := c.FS.ReadFile(ctx, "/proc/"+proc[2]+"/cgroup")
			if err != nil {
				continue
			}
			if app, ok := appByUnit[unitFromCgroup(string(data))]; ok {
				deps[app] = true
			}
		}
	}
}

func (c Collector) addUDPLineUnitDependencies(ctx context.Context, rows []rawUDPSocket, scope []plan.UDPEndpoint, appByUnit map[string]string, deps map[string]bool) {
	for _, row := range rows {
		if !udpScopeOverlaps(scope, row.socket.Address, row.socket.Port) {
			continue
		}
		matches := processPattern.FindAllStringSubmatch(row.line.Text, -1)
		if len(matches) != 1 {
			continue
		}
		data, err := c.FS.ReadFile(ctx, "/proc/"+matches[0][2]+"/cgroup")
		if err != nil {
			continue
		}
		if app, ok := appByUnit[unitFromCgroup(string(data))]; ok {
			deps[app] = true
		}
	}
}

func statusRetiredScope(selected string, apps []target.App, control *target.ControlInventory) ([]target.Port, []plan.UDPEndpoint, bool) {
	var selectedApp *target.App
	for i := range apps {
		if apps[i].Name == selected {
			selectedApp = &apps[i]
			break
		}
	}
	if selectedApp == nil || !selectedApp.UnitsAbsent() || control == nil {
		return nil, nil, false
	}
	for _, ca := range control.Apps {
		if ca.Name != selected {
			continue
		}
		retired := ca.Status == target.Absent && (control.Target != nil || ca.NeverReleased)
		if !retired {
			return nil, nil, false
		}
		var udp []plan.UDPEndpoint
		if ca.RetiredUDP != nil && ca.RetiredUDP.Status == target.KnownStatus && ca.RetiredUDP.Value != nil {
			for _, ep := range *ca.RetiredUDP.Value {
				udp = append(udp, plan.UDPEndpoint{Family: ep.Family, BindAddress: ep.BindAddress, HostPort: ep.HostPort})
			}
		}
		return ca.RetiredPorts, udp, true
	}
	return nil, nil, false
}

func statusUDPScope(app string, artifacts appArtifacts, control *target.ControlInventory) []plan.UDPEndpoint {
	var endpoints []plan.UDPEndpoint
	add := func(addr string, port target.Port) {
		if addr == "" || port == 0 {
			return
		}
		family := "ipv6"
		if parsed, err := netip.ParseAddr(addr); err == nil && parsed.Is4() {
			family = "ipv4"
		}
		ep := plan.UDPEndpoint{Family: family, BindAddress: addr, HostPort: port}
		if !slices.Contains(endpoints, ep) {
			endpoints = append(endpoints, ep)
		}
	}
	if pub, ok := artifacts.publications[app]; ok && pub.hasUDP() {
		add(pub.UDPAddress, pub.UDPHost)
	}
	if stem, ok := artifacts.stems[app]; ok {
		if pinned, ok := pinnedListenerPort(string(artifacts.containers[stem+".container"])); ok && pinned.hasUDP() {
			add(pinned.UDPAddress, pinned.UDPHost)
		}
	}
	if control == nil {
		return endpoints
	}
	for _, ca := range control.Apps {
		if ca.Name != app {
			continue
		}
		if ca.UDP != nil {
			add(ca.UDP.Publication.BindAddress, ca.UDP.Publication.HostPort)
		}
		if ca.RetiredUDP != nil && ca.RetiredUDP.Status == target.KnownStatus && ca.RetiredUDP.Value != nil {
			for _, ep := range *ca.RetiredUDP.Value {
				add(ep.BindAddress, ep.HostPort)
			}
		}
	}
	for _, row := range control.UDPReservations {
		if row.App == app {
			add(row.BindAddress, row.HostPort)
		}
	}
	return endpoints
}

func udpScopeOverlaps(endpoints []plan.UDPEndpoint, addr string, port target.Port) bool {
	for _, ep := range endpoints {
		if ep.Overlaps(addr, port) {
			return true
		}
	}
	return false
}
