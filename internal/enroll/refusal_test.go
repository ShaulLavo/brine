package enroll

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestPlanRefusalNamesEachFact(t *testing.T) {
	unknownVersion := target.Observation[string]{Status: target.Unknown}
	for _, tc := range []struct {
		name  string
		alter func(*Facts)
		want  []result.RefusedFact
	}{
		{"os", func(f *Facts) { f.Snapshot.OS.Version = "12" }, refused("os", "unsupported")},
		{"arch", func(f *Facts) { f.Snapshot.Arch = "riscv64" }, refused("arch", "unsupported")},
		{"cgroup unknown", func(f *Facts) { f.Snapshot.CgroupV2 = target.Observation[bool]{Status: target.Unknown} }, refused("cgroup_v2", "unknown")},
		{"cgroup v1", func(f *Facts) { f.Snapshot.CgroupV2 = target.Known(false) }, refused("cgroup_v2", "unsupported")},
		{"systemd unknown", func(f *Facts) { f.Snapshot.Versions.Systemd = unknownVersion }, refused("versions.systemd", "unknown")},
		{"systemd unsupported", func(f *Facts) { f.Snapshot.Versions.Systemd = target.Known("252") }, refused("versions.systemd", "unsupported")},
		{"podman unknown", func(f *Facts) { f.Snapshot.Versions.Podman = unknownVersion }, refused("versions.podman", "unknown")},
		{"podman binary missing", func(f *Facts) { f.Snapshot.Versions.Podman = target.Observation[string]{Status: target.Absent} }, refused("versions.podman", "missing")},
		{"podman unsupported", func(f *Facts) { f.Snapshot.Versions.Podman = target.Known("9.0") }, refused("versions.podman", "unsupported")},
		{"caddy unknown", func(f *Facts) { f.Snapshot.Versions.Caddy = unknownVersion }, refused("versions.caddy", "unknown")},
		{"passt unknown", func(f *Facts) { f.Snapshot.Versions.Passt = unknownVersion }, refused("versions.passt", "unknown")},
		{"fuse-overlayfs", func(f *Facts) { f.Packages["fuse-overlayfs"] = "1.13-1" }, refused("packages.fuse-overlayfs", "unsupported")},
		{"polkitd", func(f *Facts) { f.Packages["polkitd"] = "125-1" }, refused("packages.polkitd", "unsupported")},
		{"no install candidate", func(f *Facts) { delete(f.Packages, "uidmap") }, refused("package_install.uidmap", "missing")},
		{"unsupported candidate", func(f *Facts) {
			delete(f.Packages, "uidmap")
			f.PackageInstall = []Package{{Name: "uidmap", Version: "1:4.13-1"}}
		}, refused("package_install.uidmap", "unsupported")},
		{"duplicate candidate", func(f *Facts) {
			delete(f.Packages, "uidmap")
			f.PackageInstall = []Package{{Name: "uidmap:arm64", Version: "1:4.17.4-2"}, {Name: "uidmap:amd64", Version: "1:4.17.4-2"}}
		}, refused("package_install.uidmap", "conflict")},
		{"unowned runner", func(f *Facts) { f.Snapshot.Runner.User = target.Known("brine") }, refused("runner.user", "conflict")},
		{"unknown runner", func(f *Facts) { f.Snapshot.Runner.User = target.Observation[string]{Status: target.Unknown} }, refused("runner.user", "unknown")},
		{"ssh authorization", func(f *Facts) { f.SSHAuthorizationChecked = false }, refused("ssh_authorization", "unknown")},
		{"permit environment unknown", func(f *Facts) { f.PermitUserEnvironment = "" }, refused("permit_user_environment", "unknown")},
		{"permit environment", func(f *Facts) { f.PermitUserEnvironment = "yes" }, refused("permit_user_environment", "unsupported")},
		{"PAM unknown", func(f *Facts) { f.PAMChecked = false }, refused("pam_user_environment", "unknown")},
		{"PAM environment", func(f *Facts) { f.PAMUserEnvironment = true }, refused("pam_user_environment", "conflict")},
		{"used ports unknown", func(f *Facts) { f.Snapshot.UsedPorts = target.Observation[[]target.Port]{Status: target.Unknown} }, refused("used_ports", "unknown")},
		{"port owners unknown", func(f *Facts) { f.Snapshot.PortOwners = target.Observation[[]target.PortOwner]{Status: target.Unknown} }, refused("port_owners", "unknown")},
		{"proxy on 443", func(f *Facts) {
			f.Snapshot.PortOwners = target.Known([]target.PortOwner{{Port: 443, Process: "nginx"}})
		}, refused("port_owners.443", "conflict")},
		{"unowned port 80", func(f *Facts) { f.Snapshot.UsedPorts = target.Known([]target.Port{80}) }, refused("port_owners.80", "unknown")},
		{"several facts", func(f *Facts) {
			f.Snapshot.Versions.Podman = unknownVersion
			f.Snapshot.Versions.Caddy = unknownVersion
			delete(f.Packages, "polkitd")
		}, append(append(refused("versions.podman", "unknown"), refused("versions.caddy", "unknown")...), refused("package_install.polkitd", "missing")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := supported()
			tc.alter(&f)
			_, err := MakePlan(f)
			if got := refusedFactsOf(t, err); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("refused facts = %v, want %v", got, tc.want)
			}
		})
	}
}

// Debian's security updates raise a package's patch version within Debian 13.
func TestSecurityUpdatesOfInstallCandidatesAreAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, updated, nextSeries string
	}{
		{"uidmap", "1:4.17.5-0+deb13u1", "1:4.18.0-1"},
		{"dbus-user-session", "1.16.6-0+deb13u1", "1.18.0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := supported()
			delete(f.Packages, tc.name)
			f.PackageInstall = []Package{{Name: tc.name, Version: tc.updated}}
			if _, err := MakePlan(f); err != nil {
				t.Fatalf("refused %s: %v", tc.updated, err)
			}
			f.PackageInstall[0].Version = tc.nextSeries
			_, err := MakePlan(f)
			want := refused("package_install."+tc.name, "unsupported")
			if got := refusedFactsOf(t, err); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: refused facts = %v, want %v", tc.nextSeries, got, want)
			}
		})
	}
}

func TestQualifiedWebPortOwnersAreAccepted(t *testing.T) {
	f := supported()
	f.Snapshot.UsedPorts = target.Known([]target.Port{80, 443})
	f.Snapshot.PortOwners = target.Known([]target.PortOwner{{Port: 80, Process: "caddy"}, {Port: 443, Process: "caddy"}})
	if _, err := MakePlan(f); err != nil {
		t.Fatal(err)
	}
}

func TestMissingPackagesRefusalNamesEachPackage(t *testing.T) {
	got := refusedFactsOf(t, missingPackagesRefusal([]string{"podman", "uidmap"}))
	want := append(refused("packages.podman", "missing"), refused("packages.uidmap", "missing")...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("refused facts = %v, want %v", got, want)
	}
	if missingPackagesRefusal(nil) != nil {
		t.Fatal("no missing packages still refused")
	}
}

func refused(fact, reason string) []result.RefusedFact {
	return []result.RefusedFact{{Fact: fact, Reason: reason}}
}

func refusedFactsOf(t *testing.T, err error) []result.RefusedFact {
	t.Helper()
	var refusal *result.Error
	if !errors.As(err, &refusal) || refusal.Code() != result.EnrollmentRefused {
		t.Fatalf("error = %v, want enrollment_refused", err)
	}
	details, ok := refusal.Details().(*result.EnrollmentDiagnostics)
	if !ok || !knownRefusals(details.Facts) {
		t.Fatalf("details = %#v, want facts from the refusal vocabulary", refusal.Details())
	}
	return details.Facts
}

func TestRefusalsOutsideTheVocabularyAreInternalErrors(t *testing.T) {
	for _, tt := range [][2]string{{"packages.docker", "missing"}, {"versions.podman", "timed out"}} {
		r := refusals{}
		r.add("versions.caddy", "unknown")
		r.add(tt[0], tt[1])
		err := result.Classify(r.err())
		if err.Code() != result.InternalError || err.Details() != nil {
			t.Errorf("%s %s: code %s details %#v, want internal_error without facts", tt[0], tt[1], err.Code(), err.Details())
		}
	}
	var listed refusals
	listed.add("versions.podman", "unknown")
	if result.Classify(listed.err()).Code() != result.EnrollmentRefused {
		t.Fatal("a listed refusal was not published")
	}
}
