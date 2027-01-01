package inventory

import (
	"context"
	"encoding/json"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/target"
)

var renderedUnitMarker = regexp.MustCompile(`^# Brine-owned plan=sha256:[0-9a-f]{64}\n`)

const runtimePortFormat = `{"name":{{json .Name}},"running":{{json .State.Running}},"unit":{{json (index .Config.Labels "PODMAN_SYSTEMD_UNIT")}},"network":{{json .HostConfig.NetworkMode}},"ports":{{json .NetworkSettings.Ports}}}`

type publication struct {
	Host         target.Port
	Container    target.Port
	UDPAddress   string
	UDPHost      target.Port
	UDPContainer target.Port
	NetworkMode  string
}

func (p publication) hasUDP() bool { return p.UDPAddress != "" }

func samePublicationMapping(a, b publication) bool {
	return a.Host == b.Host && a.Container == b.Container && a.UDPAddress == b.UDPAddress && a.UDPHost == b.UDPHost && a.UDPContainer == b.UDPContainer
}

type containerListing struct {
	valid bool
	// units maps every container name to its service label, empty without one.
	units map[string]string
}

// hasApp counts a brine-NAME container as NAME's. With prefixedOwned, the one
// container with both the name and the unit of the app brine-NAME is that app's.
func (l containerListing) hasApp(name string, prefixedOwned bool) bool {
	unit, prefixedName, prefixedUnit := name+".service", "systemd-brine-"+name, "brine-"+name+".service"
	for rowName, rowUnit := range l.units {
		if prefixedOwned && rowName == prefixedName && rowUnit == prefixedUnit {
			continue
		}
		if rowName == name || rowName == "systemd-"+name || rowName == prefixedName || rowUnit == unit || rowUnit == prefixedUnit {
			return true
		}
	}
	return false
}

func (l containerListing) hasContainer(name string) bool {
	_, listed := l.units[name]
	return listed
}

func (c Collector) ensureContainerListing(ctx context.Context, artifacts *appArtifacts) containerListing {
	if !artifacts.listingRead {
		artifacts.listing = c.readContainerListing(ctx)
		artifacts.listingRead = true
	}
	return artifacts.listing
}

func (c Collector) readContainerListing(ctx context.Context) containerListing {
	out, err := c.probe(ctx, containerOutputLimit, "podman", "--remote=false", "ps", "--all", "--format", containerInventoryFormat)
	if err != nil {
		return containerListing{}
	}
	return parseContainerListing(out)
}

type containerListingRecord struct {
	Name *string `json:"name"`
	Unit *string `json:"unit"`
}

func parseContainerListing(out string) containerListing {
	units := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		record, ok := decodeContainerListingLine(line)
		if !ok {
			return containerListing{}
		}
		if _, repeated := units[*record.Name]; repeated {
			return containerListing{}
		}
		units[*record.Name] = *record.Unit
	}
	return containerListing{valid: true, units: units}
}

func decodeContainerListingLine(line string) (containerListingRecord, bool) {
	fields, err := strictjson.Object([]byte(line), "name", "unit")
	if err != nil {
		return containerListingRecord{}, false
	}
	name, err := strictjson.Value[string](fields["name"])
	if err != nil || !safeToken.MatchString(name) {
		return containerListingRecord{}, false
	}
	unit, err := strictjson.Value[string](fields["unit"])
	if err != nil {
		return containerListingRecord{}, false
	}
	if unit != "" && !safeToken.MatchString(unit) {
		return containerListingRecord{}, false
	}
	return containerListingRecord{Name: &name, Unit: &unit}, true
}

type runtimeRecord struct {
	Name    string                      `json:"name"`
	Running *bool                       `json:"running"`
	Unit    string                      `json:"unit"`
	Network string                      `json:"network"`
	Ports   map[string][]runtimeBinding `json:"ports"`
}

func (c Collector) queryInspectBatches(ctx context.Context, stems []string, criticalStem string) map[string]target.Observation[publication] {
	results := make(map[string]target.Observation[publication], len(stems))
	maxChunk := maxBatchForOutput(maxBatchCount, runtimeOutputLimit, containerOutputLimit)
	for _, chunk := range buildBatches(stems, criticalStem, maxChunk) {
		if ctx.Err() != nil {
			break
		}
		c.queryInspectChunk(ctx, chunk, results)
	}
	return results
}

func (c Collector) queryInspectChunk(ctx context.Context, chunk []string, results map[string]target.Observation[publication]) {
	names := make([]string, len(chunk))
	stemByName := make(map[string]string, len(chunk))
	for i, stem := range chunk {
		name := "systemd-" + stem
		names[i] = name
		stemByName[name] = stem
	}
	args := append([]string{"--remote=false", "inspect", "--type", "container", "--format", runtimePortFormat}, names...)
	limit := batchLimit(len(names), runtimeOutputLimit, containerOutputLimit)
	out, err := c.probe(ctx, limit, "podman", args...)
	if err != nil {
		markInspectUnknown(chunk, results)
		return
	}
	parsed, ok := parseInspectBatch(out, stemByName)
	if !ok {
		markInspectUnknown(chunk, results)
		return
	}
	for _, stem := range chunk {
		pub, found := parsed[stem]
		if !found {
			pub = unknown[publication]()
		}
		results[stem] = pub
	}
}

func markInspectUnknown(chunk []string, results map[string]target.Observation[publication]) {
	for _, stem := range chunk {
		results[stem] = unknown[publication]()
	}
}

func parseInspectBatch(out string, stemByName map[string]string) (map[string]target.Observation[publication], bool) {
	if strings.TrimSpace(out) == "" {
		return map[string]target.Observation[publication]{}, true
	}
	results := make(map[string]target.Observation[publication], len(stemByName))
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record runtimeRecord
		if json.Unmarshal([]byte(line), &record) != nil || record.Running == nil {
			return nil, false
		}
		stem, expected := stemByName[record.Name]
		if !expected {
			return nil, false
		}
		if _, duplicate := results[stem]; duplicate {
			return nil, false
		}
		results[stem] = decodeRuntimeRecord(record, stem)
	}
	return results, true
}

// Runtime observations never grant replacement authority. Only committed state does.
func (c Collector) livePublication(ctx context.Context, units []target.Unit) (target.Observation[publication], error) {
	container, ok := containerStem(units)
	if !ok {
		return unknown[publication](), nil
	}
	out, err := c.probe(ctx, runtimeOutputLimit, "podman", "--remote=false", "inspect", "--type", "container", "--format", runtimePortFormat, "systemd-"+container)
	if err != nil {
		return unknown[publication](), err
	}
	return parsePublication(out, container), nil
}

func parsePublication(out, container string) target.Observation[publication] {
	var record runtimeRecord
	if json.Unmarshal([]byte(out), &record) != nil || record.Running == nil || record.Name != "systemd-"+container {
		return unknown[publication]()
	}
	return decodeRuntimeRecord(record, container)
}

func decodeRuntimeRecord(record runtimeRecord, container string) target.Observation[publication] {
	unknownPort := unknown[publication]()
	if record.Unit != container+".service" {
		return unknownPort
	}
	if !*record.Running {
		return stoppedPublication(record.Ports)
	}
	var published publication
	for protocol, bindings := range record.Ports {
		if !published.addRuntimeBinding(protocol, bindings, record.Network) {
			return unknownPort
		}
	}
	if published.Host == 0 {
		return unknownPort
	}
	published.NetworkMode = record.Network
	return target.Known(published)
}

func validUDPBindAddress(value string) bool {
	address, err := netip.ParseAddr(value)
	return err == nil && address.Zone() == "" && !address.IsUnspecified() && !address.IsMulticast() && !address.Is4In6() && address.String() == value
}

func publicationPort(value string) (target.Port, bool) {
	n, err := strconv.ParseUint(value, 10, 16)
	return target.Port(n), err == nil && n >= 1024 && strconv.FormatUint(n, 10) == value
}

type runtimeBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

func (p *publication) addRuntimeBinding(protocol string, bindings []runtimeBinding, network string) bool {
	// Unbound image EXPOSE entries allocate no host port.
	if len(bindings) == 0 {
		return true
	}
	if len(bindings) != 1 {
		return false
	}
	portText, tcp := strings.CutSuffix(protocol, "/tcp")
	if !tcp {
		portText = strings.TrimSuffix(protocol, "/udp")
	}
	inside, validInside := publicationPort(portText)
	host, validHost := publicationPort(bindings[0].HostPort)
	if !validInside || !validHost {
		return false
	}
	if tcp {
		if p.Host != 0 || bindings[0].HostIP != "127.0.0.1" {
			return false
		}
		p.Host, p.Container = host, inside
		return true
	}
	if !strings.HasSuffix(protocol, "/udp") || p.hasUDP() || network != "pasta" || !validUDPBindAddress(bindings[0].HostIP) {
		return false
	}
	p.UDPAddress, p.UDPHost, p.UDPContainer = bindings[0].HostIP, host, inside
	return true
}

func (p publication) udpPublication() target.UDPPublication {
	return target.UDPPublication{BindAddress: p.UDPAddress, HostPort: p.UDPHost, ContainerPort: p.UDPContainer, NetworkMode: p.NetworkMode}
}

func stoppedPublication(ports map[string][]runtimeBinding) target.Observation[publication] {
	if ports == nil {
		return unknown[publication]()
	}
	for _, bindings := range ports {
		if len(bindings) != 0 {
			return unknown[publication]()
		}
	}
	return absent[publication]()
}
