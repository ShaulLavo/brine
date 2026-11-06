package policy

import (
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/spec"
)

// DropsPolicy contains only operator settings. Enabled is not gateway installation
// evidence, and this policy grants no upload, serving or public-hosting authority.
type DropsPolicy struct {
	Enabled           bool     `toml:"enabled" json:"enabled"`
	Zone              string   `toml:"zone" json:"zone"`
	TLS               string   `toml:"tls" json:"tls"`
	ViewPort          uint16   `toml:"view_port" json:"view_port"`
	ManagePort        uint16   `toml:"manage_port" json:"manage_port"`
	Root              string   `toml:"root" json:"root"`
	ReservedLabels    []string `toml:"reserved_labels" json:"reserved_labels"`
	TTL               string   `toml:"ttl" json:"ttl"`
	MaxInputBytes     int64    `toml:"max_input_bytes" json:"max_input_bytes"`
	MaxExpandedBytes  int64    `toml:"max_expanded_bytes" json:"max_expanded_bytes"`
	MaxFiles          int64    `toml:"max_files" json:"max_files"`
	MaxLive           int64    `toml:"max_live" json:"max_live"`
	MaxTotalBytes     int64    `toml:"max_total_bytes" json:"max_total_bytes"`
	MaxTotalInodes    int64    `toml:"max_total_inodes" json:"max_total_inodes"`
	ReserveFreeBytes  int64    `toml:"reserve_free_bytes" json:"reserve_free_bytes"`
	ReserveFreeInodes int64    `toml:"reserve_free_inodes" json:"reserve_free_inodes"`
	ShareTTLMax       string   `toml:"share_ttl_max" json:"share_ttl_max"`
	PublicEnabled     bool     `toml:"public_enabled" json:"public_enabled"`
}

// Drops returns a detached table, if present. The boolean reports table presence,
// not enabled state or installed gateway readiness.
func (p Policy) Drops() (DropsPolicy, bool) {
	if p.config == nil || p.config.Drops == nil {
		return DropsPolicy{}, false
	}
	d := *p.config.Drops
	d.ReservedLabels = slices.Clone(d.ReservedLabels)
	return d, true
}

func validDropsKeys(value any) bool {
	m, ok := value.(map[string]any)
	return ok && onlyKeys(m, "enabled", "zone", "tls", "view_port", "manage_port", "root", "reserved_labels", "ttl", "max_input_bytes", "max_expanded_bytes", "max_files", "max_live", "max_total_bytes", "max_total_inodes", "reserve_free_bytes", "reserve_free_inodes", "share_ttl_max", "public_enabled")
}

// These lexical checks use the only supported enrolled state layout. U7 must
// still prove actual no-follow roots, mount identities and allocation ownership.
const dropsStateRoot = "/home/brine/.local/state/brine"
const dropsArtifactCeiling int64 = 64 << 20

func normalizeDrops(raw *document, keys map[string]any) (drop.Namespace, error) {
	d := raw.Drops
	if d == nil {
		return drop.Namespace{}, nil
	}
	fields, _ := keys["drops"].(map[string]any) // exactKeys already checked the table shape.
	defaultDrops(d, fields)
	if _, err := drop.NewNamespace(d.Zone, nil); err != nil {
		return drop.Namespace{}, refuse("policy.invalid_drops", "drops.zone", "expected a canonical ASCII DNS zone")
	}
	d.ReservedLabels = sortedUnique(d.ReservedLabels)
	n, err := drop.NewNamespace(d.Zone, d.ReservedLabels)
	if err != nil {
		return drop.Namespace{}, refuse("policy.invalid_drops", "drops.reserved_labels", "expected canonical DNS labels")
	}
	if d.TLS != "dns01-cloudflare" {
		return drop.Namespace{}, refuse("policy.invalid_drops", "drops.tls", "only dns01-cloudflare is supported")
	}
	if d.PublicEnabled {
		return drop.Namespace{}, refuse("policy.invalid_drops", "drops.public_enabled", "public drops remain unavailable until the public admission gate ships")
	}
	if err = normalizeDropLimits(d); err != nil {
		return drop.Namespace{}, err
	}
	if err = validateDropPorts(d, raw); err != nil {
		return drop.Namespace{}, err
	}
	if err = validateDropRoot(d.Root, raw.PersistentRoots); err != nil {
		return drop.Namespace{}, err
	}
	for _, domain := range raw.AllowedDomains {
		if dropGrantOverlaps(n, domain) {
			return drop.Namespace{}, refuse("policy.drop_namespace_reserved", "allowed_domains", "app grants must not cover the drop namespace")
		}
	}
	return n, nil
}

func defaultDrop[T any](fields map[string]any, key string, value *T, fallback T) {
	if _, present := fields[key]; !present {
		*value = fallback
	}
}

func defaultDrops(d *DropsPolicy, fields map[string]any) {
	defaultDrop(fields, "tls", &d.TLS, "dns01-cloudflare")
	defaultDrop(fields, "root", &d.Root, "/home/brine/.local/state/brine-drops")
	defaultDrop(fields, "view_port", &d.ViewPort, 21991)
	defaultDrop(fields, "manage_port", &d.ManagePort, 21990)
	defaultDrop(fields, "ttl", &d.TTL, "24h")
	defaultDrop(fields, "share_ttl_max", &d.ShareTTLMax, "168h")
	defaultDrop(fields, "max_input_bytes", &d.MaxInputBytes, dropsArtifactCeiling)
	defaultDrop(fields, "max_expanded_bytes", &d.MaxExpandedBytes, dropsArtifactCeiling)
	defaultDrop(fields, "max_files", &d.MaxFiles, 10000)
	defaultDrop(fields, "max_live", &d.MaxLive, 200)
	defaultDrop(fields, "max_total_bytes", &d.MaxTotalBytes, 2<<30)
	defaultDrop(fields, "max_total_inodes", &d.MaxTotalInodes, 400000)
	defaultDrop(fields, "reserve_free_bytes", &d.ReserveFreeBytes, 4<<30)
	defaultDrop(fields, "reserve_free_inodes", &d.ReserveFreeInodes, 200000)
}

func normalizeDropLimits(d *DropsPolicy) error {
	for _, f := range []struct {
		name           string
		value, ceiling int64
	}{
		{"max_input_bytes", d.MaxInputBytes, dropsArtifactCeiling},
		{"max_expanded_bytes", d.MaxExpandedBytes, dropsArtifactCeiling},
		{"max_files", d.MaxFiles, 10000}, {"max_live", d.MaxLive, 0},
		{"max_total_bytes", d.MaxTotalBytes, 0}, {"max_total_inodes", d.MaxTotalInodes, 0},
		{"reserve_free_bytes", d.ReserveFreeBytes, 0}, {"reserve_free_inodes", d.ReserveFreeInodes, 0},
	} {
		if f.value < 1 || f.ceiling > 0 && f.value > f.ceiling {
			return refuse("policy.invalid_drops", "drops."+f.name, "expected a positive limit within the absolute ceiling")
		}
	}
	if err := normalizeDropDuration(&d.TTL, "ttl", 0); err != nil {
		return err
	}
	return normalizeDropDuration(&d.ShareTTLMax, "share_ttl_max", 7*24*time.Hour)
}

func normalizeDropDuration(text *string, key string, ceiling time.Duration) error {
	duration, err := time.ParseDuration(*text)
	if err != nil || duration <= 0 || ceiling > 0 && duration > ceiling {
		return refuse("policy.invalid_drops", "drops."+key, "expected a positive Go duration within the absolute ceiling")
	}
	*text = duration.String()
	return nil
}

func validateDropPorts(d *DropsPolicy, raw *document) error {
	for _, f := range []struct {
		name string
		port uint16
	}{{"view_port", d.ViewPort}, {"manage_port", d.ManagePort}} {
		r := PortRange{Min: spec.Port(f.port), Max: spec.Port(f.port)}
		if f.port < 1024 || d.ViewPort == d.ManagePort || containsFixedPort(r) || f.port == raw.CaddyPort || rangesOverlap(r, *raw.AppPorts) || dropUDPOverlap(r, raw.UDPGrants) {
			return refuse("policy.invalid_drops", "drops."+f.name, "gateway listeners must be distinct unprivileged ports outside app, UDP and Caddy ports")
		}
	}
	return nil
}

func dropUDPOverlap(port PortRange, grants []UDPGrant) bool {
	for _, grant := range grants {
		if rangesOverlap(port, grant.HostPorts) {
			return true
		}
	}
	return false
}

func validateDropRoot(root string, persistentRoots []string) error {
	if root == "/" || !strings.HasPrefix(root, "/") || path.Clean(root) != root || strings.Contains(root, "\\") || !cleanASCII(root) {
		return refuse("policy.invalid_drops", "drops.root", "expected a clean absolute non-root ASCII payload path")
	}
	if data.OverlappingPaths(root, dropsStateRoot) {
		return refuse("policy.invalid_drops", "drops.root", "payload root must not overlap control state or archives")
	}
	for _, other := range persistentRoots {
		if data.OverlappingPaths(root, other) {
			return refuse("policy.invalid_drops", "drops.root", "payload root must not overlap persistent data")
		}
	}
	return nil
}

func dropGrantOverlaps(n drop.Namespace, domain string) bool {
	if suffix, wildcard := strings.CutPrefix(domain, "*."); wildcard {
		return n.Zone() == suffix || strings.HasSuffix(n.Zone(), "."+suffix)
	}
	class, _ := n.Classify(domain)
	return class != drop.Outside
}

func (p Policy) checkDropDomains(domains []spec.Domain) error {
	for _, domain := range domains {
		class, _ := p.dropsNamespace.Classify(string(domain))
		if class != drop.Outside {
			return refuse("policy.drop_namespace_reserved", "domains", "app domains must remain outside the drop namespace")
		}
	}
	return nil
}
