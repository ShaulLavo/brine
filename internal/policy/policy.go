package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/cdn"
	persistent "github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/pelletier/go-toml/v2"
)

const SchemaVersion = 1

const DefaultMinimumFreeDiskBytes uint64 = 1 << 30

// Refusal diagnostics contain only package-owned text, including for malformed
// input. Category is the machine contract's refused-by-policy exit category.
type Refusal struct {
	Code    string
	Field   string
	Message string
}

func (r *Refusal) Error() string { return r.Code + " at " + r.Field + ": " + r.Message }
func (r *Refusal) Category() int { return 4 }

// Unwrap preserves the machine policy category without exposing diagnostic fields
// or caller-supplied values through the fixed-message response contract.
func (r *Refusal) Unwrap() error {
	if r.Code == "policy.registry_denied" {
		return result.New(result.PolicyRegistryDenied, nil)
	}
	return result.New(result.PolicyRefused, nil)
}
func refuse(code, field, message string) error {
	return &Refusal{Code: code, Field: field, Message: message}
}

type PortRange struct {
	Min spec.Port `toml:"min" json:"min"`
	Max spec.Port `toml:"max" json:"max"`
}
type Resources struct {
	MemoryMB  int `toml:"memory_mb" json:"memory_mb"`
	PIDsLimit int `toml:"pids_limit" json:"pids_limit"`
}
type Registry struct {
	Host               string   `toml:"host" json:"host"`
	RepositoryPrefixes []string `toml:"repository_prefixes" json:"repository_prefixes"`
}
type document struct {
	AllowArchivePurge    bool                             `toml:"allow_archive_purge" json:"allow_archive_purge,omitempty"`
	AllowLiveRestore     bool                             `toml:"allow_live_restore" json:"allow_live_restore,omitempty"`
	SpacetimeDB          *SpacetimePolicy                 `toml:"spacetimedb" json:"spacetimedb,omitempty"`
	SQLiteDataChanges    *persistent.InitializationBounds `toml:"sqlite_data_changes" json:"sqlite_data_changes,omitempty"`
	SQLiteArchiveRemoval *persistent.InitializationBounds `toml:"sqlite_archive_removal" json:"sqlite_archive_removal,omitempty"`
	DataInitialization   *persistent.InitializationBounds `toml:"data_initialization" json:"data_initialization,omitempty"`
	BackupRetention      []persistent.RetentionEvidence   `toml:"backup_retention" json:"backup_retention,omitempty"`
	Backup               *backupDocument                  `toml:"backup" json:"backup,omitempty"`
	BackupDestinations   []persistent.Destination         `toml:"backup_destinations" json:"backup_destinations,omitempty"`
	CDNBindings          []cdn.Binding                    `toml:"cdn_bindings" json:"cdn_bindings,omitempty"`
	UDPGrants            []UDPGrant                       `toml:"udp_grants" json:"udp_grants,omitempty"`
	CaddyPort            uint16                           `toml:"caddy_port" json:"caddy_port,omitempty"`
	SchemaVersion        int                              `toml:"schema_version" json:"schema_version"`
	Version              string                           `toml:"version" json:"version"`
	AllowedRegistries    []Registry                       `toml:"allowed_registries" json:"allowed_registries"`
	AllowedDomains       []string                         `toml:"allowed_domains" json:"allowed_domains"`
	AppPorts             *PortRange                       `toml:"app_ports" json:"app_ports"`
	AllowedSecrets       map[string][]string              `toml:"allowed_secrets" json:"allowed_secrets"`
	Resources            Resources                        `toml:"resources" json:"resources"`
	PersistentRoots      []string                         `toml:"persistent_roots" json:"persistent_roots"`
	MinimumFreeDiskBytes *uint64                          `toml:"minimum_free_disk_bytes" json:"minimum_free_disk_bytes"`
}

// Policy has no public constructor or writable fields. Its zero value refuses
// every normalization. Copies share only private, immutable data.
type Policy struct {
	config *document
	hash   string
}

func (p Policy) CaddyPort() uint16 {
	if p.config == nil {
		return 0
	}
	return p.config.CaddyPort
}
func (p Policy) MinimumFreeDiskBytes() uint64 {
	if p.config == nil {
		return 0
	}
	return *p.config.MinimumFreeDiskBytes
}
func (p Policy) InitializationBounds() (persistent.InitializationBounds, bool) {
	if p.config == nil || p.config.DataInitialization == nil {
		return persistent.InitializationBounds{}, false
	}
	return *p.config.DataInitialization, p.config.DataInitialization.Valid()
}
func (p Policy) SQLiteChangeBounds() (persistent.InitializationBounds, bool) {
	if p.config == nil || p.config.SQLiteDataChanges == nil {
		return persistent.InitializationBounds{}, false
	}
	return *p.config.SQLiteDataChanges, p.config.SQLiteDataChanges.Valid()
}
func (p Policy) SQLiteRemovalBounds() (persistent.InitializationBounds, bool) {
	if p.config == nil || p.config.SQLiteArchiveRemoval == nil {
		return persistent.InitializationBounds{}, false
	}
	return *p.config.SQLiteArchiveRemoval, p.config.SQLiteArchiveRemoval.Valid()
}
func (p Policy) Hash() string { return p.hash }
func (p Policy) AllowsArchivePurge() bool {
	return p.config != nil && p.config.AllowArchivePurge
}

func (p Policy) AllowsLiveRestore() bool {
	return p.config != nil && p.config.AllowLiveRestore
}
func (p Policy) Version() string {
	if p.config == nil {
		return ""
	}
	return p.config.Version
}
func (p Policy) CanonicalBytes() ([]byte, error) {
	if p.config == nil {
		return nil, refuse("policy.required", "$", "explicit operator policy is required")
	}
	return json.Marshal(p.config)
}
func (p Policy) PersistentRoots() []string {
	if p.config == nil {
		return nil
	}
	return slices.Clone(p.config.PersistentRoots)
}
func (p Policy) AppPorts() PortRange {
	if p.config == nil {
		return PortRange{}
	}
	return *p.config.AppPorts
}

func (p Policy) UDPGrant(app string) (UDPGrant, bool) {
	if p.config == nil {
		return UDPGrant{}, false
	}
	for _, grant := range p.config.UDPGrants {
		if grant.App == app {
			return grant, true
		}
	}
	return UDPGrant{}, false
}

func (p Policy) CDNBinding(reference, app string) (cdn.Binding, bool) {
	if p.config == nil {
		return cdn.Binding{}, false
	}
	for _, binding := range p.config.CDNBindings {
		if binding.Reference == reference && binding.App == app {
			return cloneCDNBinding(binding), true
		}
	}
	return cdn.Binding{}, false
}

func cloneCDNBinding(binding cdn.Binding) cdn.Binding {
	binding.Cache.Extensions = slices.Clone(binding.Cache.Extensions)
	binding.AllowedEdges = slices.Clone(binding.AllowedEdges)
	return binding
}

var revisionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var referencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,252}$`)

func Parse(data []byte) (Policy, error) {
	bad := func(code, field, message string) (Policy, error) { return Policy{}, refuse(code, field, message) }
	if len(data) > 1<<20 {
		return bad("policy.too_large", "$", "policy exceeds 1 MiB")
	}
	var raw document
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&raw); err != nil {
		return bad("policy.invalid_document", "$", "invalid policy syntax, field, type, or table shape")
	}
	var keys map[string]any
	if err := toml.Unmarshal(data, &keys); err != nil || !exactKeys(keys) {
		return bad("policy.invalid_document", "$", "invalid policy field or table shape")
	}
	if err := normalizeCDNBindings(&raw); err != nil {
		return Policy{}, err
	}
	if _, err := normalizeBackup(raw.Backup); err != nil {
		return Policy{}, err
	}
	if raw.SpacetimeDB != nil && !raw.SpacetimeDB.Valid() {
		return bad("policy.invalid_spacetimedb", "spacetimedb", "explicit bounded license and backup review facts are required")
	}
	seenDestinations := map[persistent.BackupDestinationRef]bool{}
	for _, d := range raw.BackupDestinations {
		if d.Validate() != nil || seenDestinations[d.Reference] {
			return bad("policy.invalid_backup_destination", "backup_destinations", "invalid or duplicate backup destination")
		}
		seenDestinations[d.Reference] = true
	}
	slices.SortFunc(raw.BackupDestinations, func(a, b persistent.Destination) int {
		return strings.Compare(string(a.Reference), string(b.Reference))
	})
	seenRetention := map[persistent.BackupDestinationRef]bool{}
	for _, e := range raw.BackupRetention {
		if !e.Valid() || seenRetention[e.Destination] || !seenDestinations[e.Destination] {
			return bad("policy.invalid_backup_retention", "backup_retention", "retention evidence must bind an authorized destination and bounded freshness")
		}
		seenRetention[e.Destination] = true
		matched := retentionDestinationMatches(raw.BackupDestinations, e)
		if !matched {
			return bad("policy.invalid_backup_retention", "backup_retention", "retention evidence does not match destination")
		}
	}
	slices.SortFunc(raw.BackupRetention, func(a, b persistent.RetentionEvidence) int {
		return strings.Compare(string(a.Destination), string(b.Destination))
	})
	if raw.SQLiteDataChanges != nil && !raw.SQLiteDataChanges.Valid() {
		return bad("policy.invalid_change_bounds", "sqlite_data_changes", "positive bounded backup age, restore age and recovery window are required")
	}
	if raw.SQLiteArchiveRemoval != nil && !raw.SQLiteArchiveRemoval.Valid() {
		return bad("policy.invalid_removal_bounds", "sqlite_archive_removal", "positive bounded backup age, restore age and recovery window are required")
	}
	if raw.DataInitialization != nil && !raw.DataInitialization.Valid() {
		return bad("policy.invalid_initialization_bounds", "data_initialization", "positive bounded backup age, restore age and recovery window are required")
	}
	if raw.SchemaVersion != SchemaVersion {
		return bad("policy.schema_version", "schema_version", "only schema version 1 is supported")
	}
	if !revisionPattern.MatchString(raw.Version) {
		return bad("policy.invalid_version", "version", "operator revision is required and must be a bounded token")
	}
	if raw.MinimumFreeDiskBytes == nil {
		minimum := DefaultMinimumFreeDiskBytes
		raw.MinimumFreeDiskBytes = &minimum
	}
	if *raw.MinimumFreeDiskBytes == 0 {
		return bad("policy.invalid_disk_minimum", "minimum_free_disk_bytes", "a positive minimum free disk size is required")
	}
	if raw.AppPorts == nil {
		raw.AppPorts = &PortRange{Min: 20000, Max: 20999}
	}
	if raw.AppPorts.Min < 1024 || raw.AppPorts.Max < raw.AppPorts.Min {
		return bad("policy.invalid_ports", "app_ports", "expected an ordered unprivileged port range")
	}
	seenUDPApps := map[string]bool{}
	for i := range raw.UDPGrants {
		grant := &raw.UDPGrants[i]
		if seenUDPApps[grant.App] || grant.Validate(*raw.AppPorts) != nil {
			return bad("policy.invalid_udp_grant", fmt.Sprintf("udp_grants[%d]", i), "invalid or duplicate UDP grant")
		}
		seenUDPApps[grant.App] = true
		if udpGrantsOverlap(*grant, raw.UDPGrants[:i]) {
			return bad("policy.invalid_udp_grant", fmt.Sprintf("udp_grants[%d].host_ports", i), "UDP grant range overlaps another grant")
		}
	}
	slices.SortFunc(raw.UDPGrants, func(a, b UDPGrant) int { return strings.Compare(a.App, b.App) })
	if raw.Resources.MemoryMB < 1 || raw.Resources.MemoryMB > 2147483647 || raw.Resources.PIDsLimit < 1 || raw.Resources.PIDsLimit > 2147483647 {
		return bad("policy.invalid_resources", "resources", "positive 32-bit resource ceilings are required")
	}
	for i := range raw.AllowedRegistries {
		r := &raw.AllowedRegistries[i]
		if !cleanASCII(r.Host) || strings.ContainsAny(r.Host, "/@") {
			return bad("policy.invalid_registry", "allowed_registries", "expected an exact ASCII registry host with optional port")
		}
		r.Host = strings.ToLower(r.Host)
		if !validImage(r.Host, "probe") {
			return bad("policy.invalid_registry", "allowed_registries", "expected an exact ASCII registry host with optional port")
		}
		if !validRegistryPrefixes(*r) {
			return bad("policy.invalid_registry", "allowed_registries", "expected lowercase repository path prefixes")
		}
		r.RepositoryPrefixes = sortedUnique(r.RepositoryPrefixes)
	}
	slices.SortFunc(raw.AllowedRegistries, func(a, b Registry) int { return strings.Compare(a.Host, b.Host) })
	for i := 1; i < len(raw.AllowedRegistries); i++ {
		if raw.AllowedRegistries[i-1].Host == raw.AllowedRegistries[i].Host {
			return bad("policy.invalid_registry", "allowed_registries", "duplicate registry hosts are unsupported")
		}
	}
	if raw.AllowedRegistries == nil {
		raw.AllowedRegistries = []Registry{}
	}
	for i, d := range raw.AllowedDomains {
		if !cleanASCII(d) {
			return bad("policy.invalid_domain", "allowed_domains", "expected exact ASCII DNS names or wildcard suffixes without IDN")
		}
		d = strings.ToLower(d)
		if !validDomain(strings.TrimPrefix(d, "*.")) {
			return bad("policy.invalid_domain", "allowed_domains", "expected exact ASCII DNS names or wildcard suffixes without IDN")
		}
		raw.AllowedDomains[i] = d
	}
	raw.AllowedDomains = sortedUnique(raw.AllowedDomains)
	if raw.AllowedSecrets == nil {
		raw.AllowedSecrets = map[string][]string{}
	}
	for name, refs := range raw.AllowedSecrets {
		probe := probeApp()
		probe["name"] = name
		if _, e := parseMap(probe); e != nil {
			return bad("policy.invalid_secrets", "allowed_secrets", "expected valid app names")
		}
		if !validPolicySecretRefs(name, refs) {
			return bad("policy.invalid_secrets", "allowed_secrets", "expected secret reference names, never values")
		}
		raw.AllowedSecrets[name] = sortedUnique(refs)
	}
	for _, root := range raw.PersistentRoots {
		if root == "/" || !strings.HasPrefix(root, "/") || path.Clean(root) != root || strings.ContainsAny(root, "\\") || !cleanASCII(root) {
			return bad("policy.invalid_roots", "persistent_roots", "expected clean absolute non-root ASCII data paths")
		}
	}
	raw.PersistentRoots = sortedUnique(raw.PersistentRoots)
	for i, root := range raw.PersistentRoots {
		if policyRootsOverlap(root, raw.PersistentRoots[:i]) {
			return bad("policy.invalid_roots", "persistent_roots", "persistent roots must not overlap")
		}
	}
	canonical, e := json.Marshal(raw)
	if e != nil {
		return bad("policy.invalid_document", "$", "policy could not be canonicalized")
	}
	sum := sha256.Sum256(canonical)
	return Policy{config: &raw, hash: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

func exactKeys(keys map[string]any) bool {
	if !onlyKeys(keys, "schema_version", "version", "allowed_registries", "allowed_domains", "app_ports", "allowed_secrets", "resources", "persistent_roots", "minimum_free_disk_bytes", "caddy_port", "backup", "backup_destinations", "backup_retention", "sqlite_data_changes", "sqlite_archive_removal", "data_initialization", "spacetimedb", "allow_live_restore", "allow_archive_purge", "cdn_bindings", "udp_grants") {
		return false
	}
	if v, ok := keys["cdn_bindings"]; ok && !exactCDNBindingRows(v) {
		return false
	}
	for key, allowed := range map[string][]string{"sqlite_data_changes": {"max_backup_age_seconds", "max_restore_test_age_seconds", "recovery_window_seconds"}, "sqlite_archive_removal": {"max_backup_age_seconds", "max_restore_test_age_seconds", "recovery_window_seconds"}, "spacetimedb": {"license_use", "license_authority", "capture_interval_seconds", "verification_interval_seconds", "max_remote_loss_seconds", "max_maintenance_seconds"}, "data_initialization": {"max_backup_age_seconds", "max_restore_test_age_seconds", "recovery_window_seconds"}, "backup": {"min_sync_interval", "max_sync_interval", "snapshot_interval", "min_snapshot_interval", "max_snapshot_interval"}, "app_ports": {"min", "max"}, "resources": {"memory_mb", "pids_limit"}} {
		v, present := keys[key]
		if !present {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok || !onlyKeys(m, allowed...) {
			return false
		}
	}
	if v, ok := keys["backup_retention"]; ok && !exactPolicyRows(v, "destination", "endpoint", "bucket", "base_prefix", "verification_id", "verified_at", "freshness_seconds", "no_object_expiration") {
		return false
	}
	if v, ok := keys["backup_destinations"]; ok && !exactPolicyRows(v, "reference", "endpoint", "region", "bucket", "base_prefix", "path_style", "credential_ref") {
		return false
	}
	if v, ok := keys["allowed_registries"]; ok && !exactPolicyRows(v, "host", "repository_prefixes") {
		return false
	}
	if v, ok := keys["udp_grants"]; ok && !validUDPPolicyKeys(v) {
		return false
	}

	return true
}

func normalizeCDNBindings(raw *document) error {
	seenReferences := map[string]bool{}
	hostOwners := map[string]string{}
	for i, binding := range raw.CDNBindings {
		canonical, err := binding.CanonicalBytes()
		if err != nil || seenReferences[binding.Reference] {
			return refuse("policy.invalid_cdn_binding", "cdn_bindings", "invalid or duplicate CDN binding")
		}
		owner := string(binding.Target) + ":" + binding.App
		if prior, ok := hostOwners[binding.Hostname]; ok && prior != owner {
			return refuse("policy.invalid_cdn_binding", "cdn_bindings", "CDN hostname must belong to one target and app")
		}
		normalized, err := cdn.ParseBinding(canonical)
		if err != nil {
			return refuse("policy.invalid_cdn_binding", "cdn_bindings", "CDN binding could not be canonicalized")
		}
		raw.CDNBindings[i] = normalized
		seenReferences[binding.Reference] = true
		hostOwners[binding.Hostname] = owner
	}
	slices.SortFunc(raw.CDNBindings, func(a, b cdn.Binding) int { return strings.Compare(a.Reference, b.Reference) })
	return nil
}

func exactCDNBindingRows(value any) bool {
	rows, ok := value.([]any)
	if !ok {
		return false
	}
	for _, row := range rows {
		binding, ok := row.(map[string]any)
		if !ok || !exactCDNBindingKeys(binding) {
			return false
		}
	}
	return true
}

func exactCDNBindingKeys(binding map[string]any) bool {
	if !onlyKeys(binding, "reference", "app", "target", "hostname", "origin", "cache", "allowed_edges", "traffic", "traffic_authority") {
		return false
	}
	for key, allowed := range map[string][]string{"origin": {"address", "host", "tls_name"}, "cache": {"prefix", "extensions", "ttl_seconds"}, "traffic": {"reference", "driver", "fingerprint"}, "traffic_authority": {"resource_id", "hostname", "before"}} {
		if v, ok := binding[key]; ok && !onlyTableKeys(v, allowed...) {
			return false
		}
	}
	return onlyTableRowsKeys(binding["allowed_edges"], "reference", "driver", "fingerprint")
}

func onlyTableKeys(value any, allowed ...string) bool {
	table, ok := value.(map[string]any)
	return ok && onlyKeys(table, allowed...)
}

func onlyTableRowsKeys(value any, allowed ...string) bool {
	rows, ok := value.([]any)
	if !ok {
		return false
	}
	for _, row := range rows {
		if !onlyTableKeys(row, allowed...) {
			return false
		}
	}
	return true
}

func onlyKeys(m map[string]any, allowed ...string) bool {
	for k := range m {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}
func sortedUnique(items []string) []string {
	out := append([]string{}, items...)
	slices.Sort(out)
	return slices.Compact(out)
}
func cleanASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 33 || s[i] > 126 {
			return false
		}
	}
	return true
}
func probeApp() map[string]any {
	return map[string]any{"schema_version": 1, "name": "probe", "image": "registry.example.com/probe@sha256:" + strings.Repeat("a", 64), "container_port": 3000, "domains": []string{"probe.example.com"}}
}
func parseMap(m map[string]any) (spec.App, error) {
	b, e := toml.Marshal(m)
	if e != nil {
		return spec.App{}, e
	}
	return spec.Parse(b)
}
func validImage(host, repo string) bool {
	m := probeApp()
	m["image"] = host + "/" + repo + "@sha256:" + strings.Repeat("a", 64)
	_, e := parseMap(m)
	return e == nil
}
func validDomain(d string) bool {
	m := probeApp()
	m["domains"] = []string{d}
	_, e := parseMap(m)
	return e == nil
}

func (p Policy) BackupDestination(ref persistent.BackupDestinationRef) (persistent.Destination, bool) {
	if p.config != nil {
		for _, d := range p.config.BackupDestinations {
			if d.Reference == ref {
				return d, true
			}
		}
	}
	return persistent.Destination{}, false
}

func (p Policy) BackupRetention(ref persistent.BackupDestinationRef) (persistent.RetentionEvidence, bool) {
	if p.config != nil {
		for _, e := range p.config.BackupRetention {
			if e.Destination == ref {
				return e, true
			}
		}
	}
	return persistent.RetentionEvidence{}, false
}

func retentionDestinationMatches(destinations []persistent.Destination, e persistent.RetentionEvidence) bool {
	for _, d := range destinations {
		if d.Reference == e.Destination && d.Endpoint == e.Endpoint && d.Bucket == e.Bucket && d.BasePrefix == e.BasePrefix {
			return true
		}
	}
	return false
}
func validRegistryPrefixes(r Registry) bool {
	for _, prefix := range r.RepositoryPrefixes {
		if !validImage(r.Host, prefix) || strings.ContainsAny(prefix, ":@") {
			return false
		}
	}
	return true
}
func validPolicySecretRefs(name string, refs []string) bool {
	for _, ref := range refs {
		if !referencePattern.MatchString(ref) || len("brine."+name+"."+ref+".v18446744073709551615") > 253 {
			return false
		}
	}
	return true
}
func policyRootsOverlap(root string, previous []string) bool {
	for _, other := range previous {
		if persistent.OverlappingPaths(root, other) {
			return true
		}
	}
	return false
}
func exactPolicyRows(value any, allowed ...string) bool {
	rows, ok := value.([]any)
	if !ok {
		return false
	}
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok || !onlyKeys(m, allowed...) {
			return false
		}
	}
	return true
}
