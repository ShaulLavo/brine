package plan

import (
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

// ValueChange has a nil From for creation and a nil To for removal.
// Unchanged fields are absent from ConfigurationDiff.
type ValueChange[T any] struct {
	From *T `json:"from"`
	To   *T `json:"to"`
}

type SetChange[T any] struct {
	Added   []T `json:"added"`
	Removed []T `json:"removed"`
}

type EnvironmentChange struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
}

type SecretVersion struct {
	Reference   spec.SecretReference `json:"reference"`
	VersionName string               `json:"version_name"`
}

// FileChange records delivered file digests by container path, never content.
type FileChange struct {
	Path string  `json:"path"`
	From *string `json:"from"`
	To   *string `json:"to"`
}

type SecretChange struct {
	Environment string         `json:"environment"`
	From        *SecretVersion `json:"from"`
	To          *SecretVersion `json:"to"`
}

// ConfigurationDiff records only changed settings. Environment values are
// compared transiently and never retained here or in the returned plan.
type ConfigurationDiff struct {
	UDP             *ValueChange[UDPAllocation]           `json:"udp,omitempty"`
	ReplicaSync     map[string]ValueChange[time.Duration] `json:"replica_sync,omitempty"`
	ReplicaSnapshot *ValueChange[time.Duration]           `json:"replica_snapshot,omitempty"`
	Image           *ValueChange[Image]                   `json:"image,omitempty"`
	Domains         *SetChange[spec.Domain]               `json:"domains,omitempty"`
	HostPort        *ValueChange[target.Port]             `json:"host_port,omitempty"`
	ContainerPort   *ValueChange[spec.Port]               `json:"container_port,omitempty"`
	Resources       *ValueChange[policy.Resources]        `json:"resources,omitempty"`
	Health          *ValueChange[policy.Health]           `json:"health,omitempty"`
	Environment     *EnvironmentChange                    `json:"environment,omitempty"`
	Files           []FileChange                          `json:"files,omitempty"`
	Secrets         []SecretChange                        `json:"secrets"`
}

func valueChange[T any](old *T, next T) *ValueChange[T] {
	if old != nil && reflect.DeepEqual(*old, next) {
		return nil
	}
	return &ValueChange[T]{From: old, To: &next}
}

func configurationDiff(next policy.Desired, image Image, port target.Port, secrets []SecretBinding, previous *CurrentRelease) *ConfigurationDiff {
	d := &ConfigurationDiff{Secrets: []SecretChange{}}
	old := policy.Desired{}
	oldSecrets := []SecretBinding{}
	if previous == nil {
		d.Image = valueChange[Image](nil, image)
		d.HostPort = valueChange[target.Port](nil, port)
		d.ContainerPort = valueChange[spec.Port](nil, next.ContainerPort)
		d.Resources = valueChange[policy.Resources](nil, next.Resources)
		d.Health = valueChange[policy.Health](nil, next.Health)
	} else {
		old = previous.Desired
		oldSecrets = previous.Secrets
		d.Image = valueChange(&previous.Image, image)
		d.HostPort = valueChange(&previous.HostPort, port)
		d.ContainerPort = valueChange(&old.ContainerPort, next.ContainerPort)
		d.Resources = valueChange(&old.Resources, next.Resources)
		d.Health = valueChange(&old.Health, next.Health)
	}
	if previous != nil && next.Backup != nil && old.Backup != nil {
		d.ReplicaSnapshot = valueChange(&old.Backup.SnapshotInterval, next.Backup.SnapshotInterval)
		for _, database := range next.Databases {
			for _, prior := range old.Databases {
				if database.Name == prior.Name && database.SyncInterval != prior.SyncInterval {
					if d.ReplicaSync == nil {
						d.ReplicaSync = map[string]ValueChange[time.Duration]{}
					}
					d.ReplicaSync[string(database.Name)] = *valueChange(&prior.SyncInterval, database.SyncInterval)
				}
			}
		}
	}
	domains := &SetChange[spec.Domain]{Added: []spec.Domain{}, Removed: []spec.Domain{}}
	for _, domain := range next.Domains {
		if !slices.Contains(old.Domains, domain) {
			domains.Added = append(domains.Added, domain)
		}
	}
	for _, domain := range old.Domains {
		if !slices.Contains(next.Domains, domain) {
			domains.Removed = append(domains.Removed, domain)
		}
	}
	slices.Sort(domains.Added)
	slices.Sort(domains.Removed)
	if len(domains.Added)+len(domains.Removed) > 0 {
		d.Domains = domains
	}
	env := &EnvironmentChange{Added: []string{}, Removed: []string{}, Changed: []string{}}
	before := map[string]string{}
	after := map[string]string{}
	for _, e := range old.Environment {
		before[e.Name] = e.Value
	}
	for _, e := range next.Environment {
		after[e.Name] = e.Value
	}
	for key, value := range after {
		if prior, ok := before[key]; !ok {
			env.Added = append(env.Added, key)
		} else if prior != value {
			env.Changed = append(env.Changed, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			env.Removed = append(env.Removed, key)
		}
	}
	slices.Sort(env.Added)
	slices.Sort(env.Removed)
	slices.Sort(env.Changed)
	if len(env.Added)+len(env.Removed)+len(env.Changed) > 0 {
		d.Environment = env
	}
	d.Files = fileChanges(old.Files, next.Files)
	prior := map[string]SecretVersion{}
	desired := map[string]SecretVersion{}
	for _, s := range oldSecrets {
		prior[s.Environment] = SecretVersion{s.Reference, s.VersionName}
	}
	for _, s := range secrets {
		desired[s.Environment] = SecretVersion{s.Reference, s.VersionName}
	}
	for key, to := range desired {
		from, ok := prior[key]
		if ok && from == to {
			continue
		}
		c := SecretChange{Environment: key, To: &to}
		if ok {
			c.From = &from
		}
		d.Secrets = append(d.Secrets, c)
	}
	for key, from := range prior {
		if _, ok := desired[key]; !ok {
			d.Secrets = append(d.Secrets, SecretChange{Environment: key, From: &from})
		}
	}
	slices.SortFunc(d.Secrets, func(a, b SecretChange) int { return strings.Compare(a.Environment, b.Environment) })
	if reflect.DeepEqual(*d, ConfigurationDiff{Secrets: []SecretChange{}}) {
		return nil
	}
	return d
}

func fileChanges(old, next []policy.File) []FileChange {
	before := map[string]string{}
	for _, f := range old {
		before[f.Path] = f.SHA256
	}
	var changes []FileChange
	for _, f := range next {
		to := f.SHA256
		from, ok := before[f.Path]
		delete(before, f.Path)
		if ok && from == to {
			continue
		}
		c := FileChange{Path: f.Path, To: &to}
		if ok {
			c.From = &from
		}
		changes = append(changes, c)
	}
	for path, digest := range before {
		changes = append(changes, FileChange{Path: path, From: &digest})
	}
	slices.SortFunc(changes, func(a, b FileChange) int { return strings.Compare(a.Path, b.Path) })
	return changes
}
