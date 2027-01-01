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

func (c Collector) enrichRuntime(ctx context.Context, s *target.Snapshot, home string, req collectionRequest, artifacts *appArtifacts, control *target.ControlInventory) rawListeners {
	if !artifacts.runner || s.Apps.Status != target.KnownStatus || s.Apps.Value == nil {
		return c.readRawListeners(ctx)
	}
	if req.mode == collectStatus {
		return c.enrichStatusRuntime(ctx, s, home, req.app, artifacts, control)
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
	return c.readRawListeners(ctx)
}

func (c Collector) enrichStatusRuntime(ctx context.Context, s *target.Snapshot, home, app string, artifacts *appArtifacts, control *target.ControlInventory) rawListeners {
	if _, ok := artifacts.stems[app]; ok {
		c.enrichAppSet(ctx, s, []string{app}, app, artifacts)
	}
	raw := c.readRawListeners(ctx)
	deps := c.statusDependencyApps(ctx, home, app, *s, *artifacts, control, raw)
	if len(deps) > 0 {
		c.enrichAppSet(ctx, s, deps, "", artifacts)
	}
	return raw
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
	inspectStems := selectInspectStems(appNames, appIndex, artifacts, listing)
	outcomes := c.queryInspectBatches(ctx, inspectStems, criticalStem)
	for _, name := range appNames {
		stem, ok := artifacts.stems[name]
		app := appIndex[name]
		if !ok || app == nil {
			continue
		}
		measured, inspected := outcomes[stem]
		if !inspected {
			continue
		}
		applyPublicationOutcome(app, measured, artifacts.inactive[name], artifacts.publications)
	}
}

func selectInspectStems(appNames []string, appIndex map[string]*target.App, artifacts *appArtifacts, listing containerListing) []string {
	inspectStems := make([]string, 0, len(appNames))
	for _, name := range appNames {
		stem, ok := artifacts.stems[name]
		app := appIndex[name]
		if !ok || app == nil {
			continue
		}
		if shouldInspectApp(app, name, stem, artifacts, listing) {
			inspectStems = append(inspectStems, stem)
		}
	}
	return inspectStems
}

func shouldInspectApp(app *target.App, name, stem string, artifacts *appArtifacts, listing containerListing) bool {
	stopped := artifacts.inactive[name]
	if !listing.valid {
		return true
	}
	if stopped && !listing.hasApp(name, artifacts.ownsPrefixed(name)) {
		app.UDPPublication = absent[target.UDPPublication]()
		return false
	}
	if !stopped && !listing.hasContainer("systemd-"+stem) {
		return false
	}
	return true
}

func applyPublicationOutcome(app *target.App, measured target.Observation[publication], stopped bool, publications map[string]publication) {
	if stopped {
		if measured.Status == target.Absent {
			app.UDPPublication = absent[target.UDPPublication]()
		}
		return
	}
	if measured.Status != target.KnownStatus {
		return
	}
	publications[app.Name] = *measured.Value
	app.AllocatedHostPort = target.Known(measured.Value.Host)
	app.UDPPublication = absent[target.UDPPublication]()
	if measured.Value.hasUDP() {
		app.UDPPublication = target.Known(measured.Value.udpPublication())
	}
}

func maxBatchForOutput(maxCount, singleLimit, aggregateLimit int) int {
	if singleLimit <= 0 || aggregateLimit <= 0 {
		return maxCount
	}
	byOutput := aggregateLimit / singleLimit
	if byOutput < 1 {
		return 1
	}
	if byOutput < maxCount {
		return byOutput
	}
	return maxCount
}

func buildBatches(items []string, critical string, maxCount int) [][]string {
	sorted := slices.Clone(items)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if critical == "" || !slices.Contains(sorted, critical) {
		return batchStrings(sorted, maxCount, maxBatchArgBytes)
	}
	rest := make([]string, 0, len(sorted)-1)
	for _, item := range sorted {
		if item != critical {
			rest = append(rest, item)
		}
	}
	chunks := [][]string{{critical}}
	return append(chunks, batchStrings(rest, maxCount, maxBatchArgBytes)...)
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
	for _, chunk := range buildBatches(stems, criticalStem, maxBatchCount) {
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
		if strings.TrimSpace(line) != "" {
			current = append(current, line)
			continue
		}
		if len(current) > 0 {
			blocks = append(blocks, current)
			current = nil
		}
	}
	if len(current) > 0 {
		blocks = append(blocks, current)
	}
	return blocks
}

func parseSystemdBlock(lines []string) (string, string, bool) {
	id, state := "", ""
	for _, line := range lines {
		key, value, ok := strings.Cut(line, "=")
		if !ok || value == "" {
			return "", "", false
		}
		if key == "Id" && id == "" {
			id = value
			continue
		}
		if key == "ActiveState" && state == "" {
			state = value
			continue
		}
		return "", "", false
	}
	return id, state, id != "" && state != ""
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

func (c Collector) statusDependencyApps(ctx context.Context, home, selected string, s target.Snapshot, artifacts appArtifacts, control *target.ControlInventory, raw rawListeners) []string {
	if !raw.ok || s.Apps.Value == nil {
		return nil
	}
	retiredPorts, _, absenceCandidate := statusRetiredScope(selected, *s.Apps.Value, control)
	udpScope := statusUDPScope(selected, *s.Apps.Value, artifacts, control)
	if !absenceCandidate && len(udpScope) == 0 {
		return nil
	}
	appByUnit, pinnedByApp := neighborBindings(selected, artifacts)
	if len(appByUnit) == 0 {
		return nil
	}
	sliceRoot, ok := c.runnerAppSliceRoot(ctx, home)
	if !ok {
		return nil
	}
	deps := map[string]bool{}
	if absenceCandidate && len(retiredPorts) > 0 {
		c.addTCPUnitDependencies(ctx, raw.tcpLines, retiredPorts, sliceRoot, appByUnit, pinnedByApp, deps)
	}
	if len(udpScope) > 0 && !malformedUDPAffectsScope(raw.malformedUDPPorts, udpScope) {
		c.addUDPUnitDependencies(ctx, raw.udpSockets, udpScope, sliceRoot, appByUnit, pinnedByApp, deps)
	}
	out := make([]string, 0, len(deps))
	for name := range deps {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func neighborBindings(selected string, artifacts appArtifacts) (map[string]string, map[string]publication) {
	appByUnit := map[string]string{}
	pinnedByApp := map[string]publication{}
	for name, stem := range artifacts.stems {
		if name == selected {
			continue
		}
		raw := artifacts.containers[stem+".container"]
		if !renderedUnitMarker.Match(raw) {
			continue
		}
		pinned, ok := pinnedListenerPort(string(raw))
		if !ok {
			continue
		}
		appByUnit[stem+".service"] = name
		pinnedByApp[name] = pinned
	}
	return appByUnit, pinnedByApp
}

func (c Collector) addTCPUnitDependencies(ctx context.Context, lines []listenerLine, retiredPorts []target.Port, sliceRoot string, appByUnit map[string]string, pinnedByApp map[string]publication, deps map[string]bool) {
	for _, line := range lines {
		if line.Address != "127.0.0.1" || !slices.Contains(retiredPorts, line.Port) {
			continue
		}
		c.addMatchingTCPProcDeps(ctx, line, sliceRoot, appByUnit, pinnedByApp, deps)
	}
}

func (c Collector) addMatchingTCPProcDeps(ctx context.Context, line listenerLine, sliceRoot string, appByUnit map[string]string, pinnedByApp map[string]publication, deps map[string]bool) {
	for _, proc := range processPattern.FindAllStringSubmatch(line.Text, -1) {
		app, ok := c.cgroupApp(ctx, proc[2], sliceRoot, appByUnit)
		if !ok || pinnedByApp[app].Host != line.Port {
			continue
		}
		deps[app] = true
	}
}

func (c Collector) addUDPUnitDependencies(ctx context.Context, rows []rawUDPSocket, scope []plan.UDPEndpoint, sliceRoot string, appByUnit map[string]string, pinnedByApp map[string]publication, deps map[string]bool) {
	for _, row := range rows {
		if row.socket.Interface != "" || row.socket.Process == "" || !udpScopeOverlaps(scope, row.socket.Address, row.socket.Port) {
			continue
		}
		matches := processPattern.FindAllStringSubmatch(row.line.Text, -1)
		if len(matches) != 1 {
			continue
		}
		app, ok := c.cgroupApp(ctx, matches[0][2], sliceRoot, appByUnit)
		pinned := pinnedByApp[app]
		if !ok || !pinned.hasUDP() || pinned.UDPAddress != row.socket.Address || pinned.UDPHost != row.socket.Port {
			continue
		}
		deps[app] = true
	}
}

func (c Collector) cgroupApp(ctx context.Context, pid, sliceRoot string, appByUnit map[string]string) (string, bool) {
	data, err := c.FS.ReadFile(ctx, "/proc/"+pid+"/cgroup")
	if err != nil {
		return "", false
	}
	group, unified := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
	if !unified || strings.ContainsRune(group, '\n') {
		return "", false
	}
	rel, underSlice := strings.CutPrefix(group, sliceRoot)
	if !underSlice || rel == "" {
		return "", false
	}
	unit, _, _ := strings.Cut(rel, "/")
	app, ok := appByUnit[unit]
	return app, ok
}

func statusRetiredScope(selected string, apps []target.App, control *target.ControlInventory) ([]target.Port, []plan.UDPEndpoint, bool) {
	selectedApp := findTargetApp(apps, selected)
	if selectedApp == nil || !selectedApp.UnitsAbsent() || control == nil {
		return nil, nil, false
	}
	ca, ok := findControlApp(control.Apps, selected)
	if !ok || ca.Status != target.Absent || (control.Target == nil && !ca.NeverReleased) {
		return nil, nil, false
	}
	return ca.RetiredPorts, controlUDPEndpoints(ca.RetiredUDP), true
}

func findTargetApp(apps []target.App, name string) *target.App {
	for i := range apps {
		if apps[i].Name == name {
			return &apps[i]
		}
	}
	return nil
}

func findControlApp(apps []target.ControlApp, name string) (target.ControlApp, bool) {
	for _, ca := range apps {
		if ca.Name == name {
			return ca, true
		}
	}
	return target.ControlApp{}, false
}

func controlUDPEndpoints(obs *target.Observation[[]target.ControlUDPEndpoint]) []plan.UDPEndpoint {
	if obs == nil || obs.Status != target.KnownStatus || obs.Value == nil {
		return nil
	}
	out := make([]plan.UDPEndpoint, 0, len(*obs.Value))
	for _, ep := range *obs.Value {
		out = append(out, plan.UDPEndpoint{Family: ep.Family, BindAddress: ep.BindAddress, HostPort: ep.HostPort})
	}
	return out
}

func statusUDPScope(app string, apps []target.App, artifacts appArtifacts, control *target.ControlInventory) []plan.UDPEndpoint {
	var endpoints []plan.UDPEndpoint
	if pub, ok := artifacts.publications[app]; ok && pub.hasUDP() {
		endpoints = appendUDPEndpoint(endpoints, pub.UDPAddress, pub.UDPHost)
	}
	if pinned, ok := pinnedAppUDP(app, artifacts); ok {
		endpoints = appendUDPEndpoint(endpoints, pinned.UDPAddress, pinned.UDPHost)
	}
	if control == nil {
		return endpoints
	}
	if ca, ok := findControlApp(control.Apps, app); ok && ca.UDP != nil {
		endpoints = appendUDPEndpoint(endpoints, ca.UDP.Publication.BindAddress, ca.UDP.Publication.HostPort)
	}
	if _, retiredUDP, active := statusRetiredScope(app, apps, control); active {
		for _, ep := range retiredUDP {
			endpoints = appendUDPEndpoint(endpoints, ep.BindAddress, ep.HostPort)
		}
	}
	for _, row := range control.UDPReservations {
		if row.App == app {
			endpoints = appendUDPEndpoint(endpoints, row.BindAddress, row.HostPort)
		}
	}
	return endpoints
}

func pinnedAppUDP(app string, artifacts appArtifacts) (publication, bool) {
	stem, ok := artifacts.stems[app]
	if !ok {
		return publication{}, false
	}
	pinned, ok := pinnedListenerPort(string(artifacts.containers[stem+".container"]))
	return pinned, ok && pinned.hasUDP()
}

func appendUDPEndpoint(endpoints []plan.UDPEndpoint, addr string, port target.Port) []plan.UDPEndpoint {
	if addr == "" || port == 0 {
		return endpoints
	}
	family := "ipv6"
	if parsed, err := netip.ParseAddr(addr); err == nil && parsed.Is4() {
		family = "ipv4"
	}
	ep := plan.UDPEndpoint{Family: family, BindAddress: addr, HostPort: port}
	if slices.Contains(endpoints, ep) {
		return endpoints
	}
	return append(endpoints, ep)
}

func malformedUDPAffectsScope(ports []target.Port, scope []plan.UDPEndpoint) bool {
	for _, port := range ports {
		if port == 0 || udpScopeHasPort(scope, port) {
			return true
		}
	}
	return false
}

func udpScopeHasPort(scope []plan.UDPEndpoint, port target.Port) bool {
	for _, ep := range scope {
		if ep.HostPort == port {
			return true
		}
	}
	return false
}

func udpScopeOverlaps(endpoints []plan.UDPEndpoint, addr string, port target.Port) bool {
	for _, ep := range endpoints {
		if ep.Overlaps(addr, port) {
			return true
		}
	}
	return false
}
