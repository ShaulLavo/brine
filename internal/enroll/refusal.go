package enroll

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

// Refusal reasons. Unknown means the host probe failed or timed out, so
// enrollment cannot tell whether the fact is acceptable.
const (
	refusedMissing     = "missing"
	refusedUnknown     = "unknown"
	refusedUnsupported = "unsupported"
	refusedConflict    = "conflict"
)

var refusalReasons = map[string]bool{refusedMissing: true, refusedUnknown: true, refusedUnsupported: true, refusedConflict: true}

// refusalFacts is every fact name enrollment can refuse. The planner, the
// prober and the client's decoder all use this one list.
var refusalFacts = func() map[string]bool {
	names := []string{
		"os", "arch", "cgroup_v2",
		"versions.systemd", "versions.podman", "versions.caddy", "versions.passt",
		"runner.user", "ssh_authorization", "permit_user_environment", "pam_user_environment",
		"used_ports", "port_owners", "port_owners.80", "port_owners.443",
	}
	for _, name := range requiredPackages {
		names = append(names, "packages."+name, "package_install."+name)
	}
	facts := make(map[string]bool, len(names))
	for _, name := range names {
		facts[name] = true
	}
	return facts
}()

// knownRefusals reports whether facts is a non-empty list drawn entirely from
// the refusal vocabulary.
func knownRefusals(facts []result.RefusedFact) bool {
	if len(facts) == 0 {
		return false
	}
	for _, fact := range facts {
		if !refusalFacts[fact.Fact] || !refusalReasons[fact.Reason] {
			return false
		}
	}
	return true
}

// refusals collects every refused host fact under a fixed name, so an operator
// sees all of them at once instead of a single generic refusal.
type refusals []result.RefusedFact

func (r *refusals) add(fact, reason string) {
	*r = append(*r, result.RefusedFact{Fact: fact, Reason: reason})
}

// err publishes the refused facts. A fact or reason outside refusalFacts and
// refusalReasons is a programming error: it becomes internal_error with no
// facts, which also fails the test that exercises that producer.
func (r refusals) err() error {
	if len(r) == 0 {
		return nil
	}
	if !knownRefusals(r) {
		return result.New(result.InternalError, errors.New("enrollment refusal outside the vocabulary"))
	}
	return result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{Facts: r})
}

// missingPackagesRefusal reports required runtime packages that are not installed.
func missingPackagesRefusal(names []string) error {
	var r refusals
	for _, name := range names {
		r.add("packages."+name, refusedMissing)
	}
	return r.err()
}

func refusedFacts(f Facts) refusals {
	var r refusals
	r.platform(f.Snapshot)
	r.runtimeVersions(f)
	r.installedPackages(f.Packages)
	r.packageCandidates(f)
	r.access(f)
	r.webPorts(f.Snapshot)
	return r
}

func (r *refusals) platform(s target.Snapshot) {
	if s.OS.ID != "debian" || s.OS.Version != "13" {
		r.add("os", refusedUnsupported)
	}
	if s.Arch != "amd64" && s.Arch != "arm64" {
		r.add("arch", refusedUnsupported)
	}
	switch {
	case s.CgroupV2.Value == nil:
		r.add("cgroup_v2", observedReason(s.CgroupV2.Status))
	case !*s.CgroupV2.Value:
		r.add("cgroup_v2", refusedUnsupported)
	}
	r.version("versions.systemd", s.Versions.Systemd, `^257(?:[.-]|$)`)
}

// version refuses a missing, unknown or unsupported runtime version.
func (r *refusals) version(fact string, observed target.Observation[string], pattern string) {
	if observed.Value == nil {
		r.add(fact, observedReason(observed.Status))
		return
	}
	if !regexp.MustCompile(pattern).MatchString(*observed.Value) {
		r.add(fact, refusedUnsupported)
	}
}

func observedReason(status target.Status) string {
	switch status {
	case target.Absent:
		return refusedMissing
	case target.Unsupported, target.KnownStatus:
		return refusedUnsupported
	}
	return refusedUnknown
}

// runtimeVersions checks the versions of installed runtime packages. Missing
// packages are judged by their install candidates instead.
func (r *refusals) runtimeVersions(f Facts) {
	v := f.Snapshot.Versions
	for _, runtime := range []struct {
		name     string
		observed target.Observation[string]
		pattern  string
	}{
		{"podman", v.Podman, `^5\.4(?:\.|$)`},
		{"caddy", v.Caddy, enrollmentCaddyRuntimePattern},
		{"passt", v.Passt, `^0\.0~git20250503\.`},
	} {
		if f.Packages[runtime.name] != "" {
			r.version("versions."+runtime.name, runtime.observed, runtime.pattern)
		}
	}
}

func (r *refusals) installedPackages(packages map[string]string) {
	for _, pkg := range []struct{ name, pattern string }{
		{"fuse-overlayfs", `^(?:[0-9]+:)?1\.14(?:-|$)`},
		{"polkitd", `^(?:[0-9]+:)?126(?:-|$)`},
	} {
		version := packages[pkg.name]
		if version != "" && !regexp.MustCompile(pkg.pattern).MatchString(version) {
			r.add("packages."+pkg.name, refusedUnsupported)
		}
	}
}

// packageCandidates accepts every patch release of a tested series, because
// Debian's security updates raise the patch version within a stable release.
var packageCandidates = []struct{ name, pattern string }{
	{"podman", `^(?:[0-9]+:)?5\.4(?:\.|-|$)`},
	{"caddy", `^(?:[0-9]+:)?2\.6(?:\.|-|$)`},
	{"passt", `^(?:[0-9]+:)?0\.0~git20250503\.`},
	{"uidmap", `^(?:[0-9]+:)?4\.17(?:\.|-|$)`},
	{"fuse-overlayfs", `^(?:[0-9]+:)?1\.14(?:-|$)`},
	{"dbus-user-session", `^(?:[0-9]+:)?1\.16(?:\.|-|$)`},
	{"polkitd", `^(?:[0-9]+:)?126(?:-|$)`},
}

// packageCandidates requires exactly one supported apt candidate for each
// missing runtime package and refuses an unsupported or duplicate candidate.
func (r *refusals) packageCandidates(f Facts) {
	for _, candidate := range packageCandidates {
		count, supported := 0, true
		pattern := regexp.MustCompile(candidate.pattern)
		for _, pkg := range f.PackageInstall {
			if strings.Split(pkg.Name, ":")[0] != candidate.name {
				continue
			}
			count++
			supported = supported && pattern.MatchString(pkg.Version)
		}
		switch {
		case !supported:
			r.add("package_install."+candidate.name, refusedUnsupported)
		case count > 1:
			r.add("package_install."+candidate.name, refusedConflict)
		case count == 0 && f.Packages[candidate.name] == "":
			r.add("package_install."+candidate.name, refusedMissing)
		}
	}
}

func (r *refusals) access(f Facts) {
	if user := f.Snapshot.Runner.User; user.Status != target.Absent && !f.OwnedRunner {
		r.add("runner.user", ownershipReason(user.Status))
	}
	if !f.SSHAuthorizationChecked {
		r.add("ssh_authorization", refusedUnknown)
	}
	switch f.PermitUserEnvironment {
	case "no":
	case "":
		r.add("permit_user_environment", refusedUnknown)
	default:
		r.add("permit_user_environment", refusedUnsupported)
	}
	switch {
	case !f.PAMChecked:
		r.add("pam_user_environment", refusedUnknown)
	case f.PAMUserEnvironment:
		r.add("pam_user_environment", refusedConflict)
	}
}

// ownershipReason separates an unreadable runner account from one that exists
// but was not created by this enrollment.
func ownershipReason(status target.Status) string {
	if status == target.Unknown {
		return refusedUnknown
	}
	return refusedConflict
}

// webPorts requires ports 80 and 443 to be free or owned only by Caddy.
func (r *refusals) webPorts(s target.Snapshot) {
	if s.UsedPorts.Value == nil {
		r.add("used_ports", refusedUnknown)
	}
	if s.PortOwners.Value == nil {
		r.add("port_owners", refusedUnknown)
	}
	if s.UsedPorts.Value == nil || s.PortOwners.Value == nil {
		return
	}
	for _, port := range []target.Port{80, 443} {
		if reason := webPortReason(port, *s.UsedPorts.Value, *s.PortOwners.Value); reason != "" {
			r.add("port_owners."+strconv.FormatUint(uint64(port), 10), reason)
		}
	}
}

func webPortReason(port target.Port, used []target.Port, owners []target.PortOwner) string {
	caddy := false
	for _, owner := range owners {
		if owner.Port != port {
			continue
		}
		if owner.Process != "caddy" {
			return refusedConflict
		}
		caddy = true
	}
	for _, p := range used {
		if p == port && !caddy {
			return refusedUnknown
		}
	}
	return ""
}
