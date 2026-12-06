package ci

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// noticesFile ships with every release. Regenerate it after a dependency or
// third_party change with:
//
//	BRINE_UPDATE_NOTICES=1 go test ./tools/ci -run TestThirdPartyNotices
const noticesFile = "../../THIRD_PARTY_NOTICES.txt"

// releaseTargets are the platforms scripts/build-release.ts builds.
var releaseTargets = []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"}

// licenceFile matches the files a module ships its licence terms and notices in.
var licenceFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|patents|unlicense)([-._].*)?$`)

// The notices file must reproduce the licence and notice files of every
// module linked into a release binary, the Go standard library, and every
// port under third_party, so binary releases meet each licence's
// redistribution terms (Apache-2.0 4(a) and 4(d), BSD and MIT notice
// clauses).
func TestThirdPartyNotices(t *testing.T) {
	got, err := renderNotices(t)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BRINE_UPDATE_NOTICES") == "1" {
		// #nosec G306 -- A public licence file in the repository.
		if err := os.WriteFile(noticesFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	// #nosec G304 -- Fixed repository path.
	want, err := os.ReadFile(noticesFile)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("THIRD_PARTY_NOTICES.txt is stale; regenerate it with BRINE_UPDATE_NOTICES=1 go test ./tools/ci -run TestThirdPartyNotices (%v)", err)
	}
}

type notice struct{ heading, dir string }

func renderNotices(t *testing.T) ([]byte, error) {
	t.Helper()
	goroot, err := goOutput(t, nil, "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	notices := []notice{{"The Go standard library and runtime", strings.TrimSpace(goroot)}}
	modules, err := linkedModules(t)
	if err != nil {
		return nil, err
	}
	notices = append(notices, modules...)
	ports, err := filepath.Glob("../../third_party/*/ORIGIN")
	if err != nil {
		return nil, err
	}
	slices.Sort(ports)
	for _, origin := range ports {
		// #nosec G304 -- Repository third_party entries.
		raw, err := os.ReadFile(origin)
		if err != nil {
			return nil, err
		}
		notices = append(notices, notice{strings.TrimSpace(string(raw)), filepath.Dir(origin)})
	}
	var b bytes.Buffer
	b.WriteString("Third-party notices for Brine release binaries\n\nBrine itself is MIT-licensed (see LICENSE). Its release binaries also contain\nthe code below. Each entry reproduces that code's licence and notice files.\n")
	for _, n := range notices {
		if err := writeNotice(&b, n); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

// linkedModules lists the non-main modules any release target links.
func linkedModules(t *testing.T) ([]notice, error) {
	seen := map[string]notice{}
	for _, platform := range releaseTargets {
		goos, goarch, _ := strings.Cut(platform, "/")
		out, err := goOutput(t, []string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0", "GOFLAGS=-mod=readonly"},
			"list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}\t{{.Dir}}{{end}}{{end}}", "../../cmd/brine")
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			heading, dir, ok := strings.Cut(line, "\t")
			if ok {
				seen[heading] = notice{heading, dir}
			}
		}
	}
	headings := make([]string, 0, len(seen))
	for heading := range seen {
		headings = append(headings, heading)
	}
	slices.Sort(headings)
	modules := make([]notice, 0, len(headings))
	for _, heading := range headings {
		modules = append(modules, seen[heading])
	}
	return modules, nil
}

func writeNotice(b *bytes.Buffer, n notice) error {
	entries, err := os.ReadDir(n.dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "\n%s\n%s\n", strings.Repeat("=", 78), n.heading)
	found := false
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !licenceFile.MatchString(entry.Name()) {
			continue
		}
		// #nosec G304 -- Licence files of linked modules and third_party ports.
		raw, err := os.ReadFile(filepath.Join(n.dir, entry.Name()))
		if err != nil {
			return err
		}
		found = true
		fmt.Fprintf(b, "%s\n--- %s ---\n\n%s\n", strings.Repeat("-", 78), entry.Name(), bytes.TrimRight(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), "\n"))
	}
	if !found {
		return fmt.Errorf("%s ships no licence file", n.heading)
	}
	return nil
}

func goOutput(t *testing.T, env []string, args ...string) (string, error) {
	command := exec.CommandContext(t.Context(), "go", args...) // #nosec G204 -- Fixed go subcommands from this test.
	command.Env = append(os.Environ(), env...)
	out, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}
