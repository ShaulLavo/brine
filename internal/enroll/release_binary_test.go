package enroll

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const releaseCommit = "1111111111111111111111111111111111111111"

func releaseIdentity() buildsource.Identity {
	source, revision := "0.1.78+"+releaseCommit, releaseCommit
	return buildsource.Identity{Version: "0.1.78", Source: &source, Revision: &revision}
}

// fakeGH answers the GitHub CLI calls releaseBinary makes and records them.
type fakeGH struct {
	commit    string
	refuse    string // file name whose attestation fails
	version   string // gh --version output; empty means a current gh
	calls     [][]string
	assetData []byte
}

func (f *fakeGH) RunInput(_ context.Context, c localexec.Command) (localexec.Output, error) {
	f.calls = append(f.calls, c.Args)
	switch {
	case c.Args[0] == "--version" && f.version != "":
		return localexec.Output{Stdout: []byte(f.version)}, nil
	case c.Args[0] == "--version":
		return localexec.Output{Stdout: []byte("gh version 2.106.1 (2026-12-04)\nhttps://github.com/cli/cli/releases/tag/v2.106.1\n")}, nil
	case c.Args[0] == "release":
		dir := c.Args[slices.Index(c.Args, "--dir")+1]
		return localexec.Output{}, writeFakeReleaseDownload(dir, f.assetData)
	case c.Args[0] == "api":
		return localexec.Output{Stdout: []byte(f.commit + "\n")}, nil
	case c.Args[0] == "attestation" && filepath.Base(c.Args[2]) == f.refuse:
		return localexec.Output{Stderr: []byte("no matching attestation")}, errors.New("exit status 1")
	}
	return localexec.Output{}, nil
}

func writeFakeReleaseDownload(dir string, assetData []byte) error {
	files := map[string][]byte{
		"brine-linux-amd64": assetData,
		"receipt.json":      []byte("{}"),
		"SHA256SUMS":        nil,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func TestReleaseBinaryVerifiesProvenanceOfEveryFile(t *testing.T) {
	gh := &fakeGH{commit: releaseCommit, assetData: []byte("not an executable")}
	client := UpgradeClient{Runner: gh, Release: releaseIdentity(), GH: "gh"}
	_, err := client.releaseBinary(t.Context(), "amd64")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal("an unreadable asset must be refused after verification", err)
	}
	attest := "--repo ShaulLavo/brine --hostname github.com --cert-identity https://github.com/ShaulLavo/brine/.github/workflows/ci.yml@refs/heads/main --deny-self-hosted-runners --source-ref refs/heads/main --source-digest " + releaseCommit
	want := []string{
		"--version",
		"release download v0.1.78 --repo github.com/ShaulLavo/brine --dir DIR --pattern brine-linux-amd64 --pattern receipt.json --pattern SHA256SUMS",
		"api --hostname github.com repos/ShaulLavo/brine/commits/refs/tags/v0.1.78 --jq .sha",
		"attestation verify DIR/brine-linux-amd64 " + attest,
		"attestation verify DIR/receipt.json " + attest,
		"attestation verify DIR/SHA256SUMS " + attest,
	}
	dir := gh.calls[1][slices.Index(gh.calls[1], "--dir")+1]
	got := make([]string, 0, len(gh.calls))
	for _, call := range gh.calls {
		got = append(got, strings.ReplaceAll(strings.Join(call, " "), dir, "DIR"))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("gh calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("download directory left behind", err)
	}
}

type releaseRefusalCase struct {
	name    string
	release buildsource.Identity
	gh      fakeGH
	calls   int
	code    result.Code
}

func TestReleaseBinaryRefusals(t *testing.T) {
	tests := []releaseRefusalCase{
		{"client is not a release build", buildsource.Identity{Version: "0.1.78", Modified: true}, fakeGH{commit: releaseCommit}, 0, result.InvalidUsage},
		{"gh before the signer fix", releaseIdentity(), fakeGH{commit: releaseCommit, version: "gh version 2.101.0 (2026-10-01)\n"}, 1, result.DependencyMissing},
		{"gh version unreadable", releaseIdentity(), fakeGH{commit: releaseCommit, version: "gh\n"}, 1, result.DependencyMissing},
		{"tag names another commit", releaseIdentity(), fakeGH{commit: strings.Repeat("2", 40)}, 3, result.InvalidUsage},
		{"receipt provenance fails", releaseIdentity(), fakeGH{commit: releaseCommit, refuse: "receipt.json"}, 5, result.InvalidUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { checkReleaseRefusal(t, tt) })
	}
}

func checkReleaseRefusal(t *testing.T, tt releaseRefusalCase) {
	t.Helper()
	client := UpgradeClient{Runner: &tt.gh, Release: tt.release, GH: "gh"}
	_, err := client.releaseBinary(t.Context(), "amd64")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != tt.code || len(tt.gh.calls) != tt.calls {
		t.Fatal(err, tt.gh.calls)
	}
}

// A failed release download names the release step, which the CLI turns
// into the --host-binary command.
func TestReleaseFailureNamesTheReleaseStep(t *testing.T) {
	client := UpgradeClient{Runner: &fakeGH{version: "gh version 2.90.0 (2026-01-01)\n"}, Release: releaseIdentity(), GH: "gh"}
	_, err := client.hostBinary(t.Context(), nil, "amd64")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.DependencyMissing {
		t.Fatal(err)
	}
	if details, ok := domain.Details().(*result.UpgradeDiagnostics); !ok || details.Step != hostupgrade.StepRelease {
		t.Fatalf("details %+v", domain.Details())
	}
}

func TestGHVersionFloor(t *testing.T) {
	for output, ok := range map[string]bool{
		"gh version 2.102.0 (2026-10-20)\n":               true,
		"gh version 3.0.0 (2027-01-01)\n":                 true,
		"gh version 2.101.9 (2026-10-10)\n":               false,
		"gh version 1.200.0 (2020-01-01)\n":               false,
		"gh version 2.102 (2026-10-20)\n":                 false,
		"gh version 99999999999999999999.0.0 (2026-10)\n": false,
		"gh version 2.99999999999999999999.0 (2026-10)\n": false,
	} {
		client := UpgradeClient{Runner: &fakeGH{version: output}}
		if err := client.checkGHVersion(t.Context(), "gh"); (err == nil) != ok {
			t.Fatalf("%q: %v", output, err)
		}
	}
}

func writeRelease(t *testing.T, receipt, sums string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "receipt.json"), []byte(receipt), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckReleaseFiles(t *testing.T) {
	binary := HostBinary{Build: upgradeTestBuild, Source: releaseCommit}
	receipt := func(version, arch string) string {
		return fmt.Sprintf(`{"source_head":%q,"version":%q,"tag":"v%s","vcs_modified":false,"artifacts":[{"name":"brine-linux-amd64","os":"linux","architecture":%q,"sha256":%q}]}`, releaseCommit, version, version, arch, upgradeTestBuild)
	}
	sums := func(r string) string {
		return upgradeTestBuild + "  brine-linux-amd64\n" + buildsource.BytesSHA256([]byte(r)) + "  receipt.json\n"
	}
	good := receipt("0.1.78", "amd64")
	if err := checkReleaseFiles(writeRelease(t, good, sums(good)), "brine-linux-amd64", "amd64", "v0.1.78", releaseCommit, "0.1.78", binary); err != nil {
		t.Fatal(err)
	}
	other := receipt("0.1.79", "amd64")
	wrongArch := receipt("0.1.78", "arm64")
	for name, dir := range map[string]string{
		"receipt outside SHA256SUMS": writeRelease(t, good, sums(other)),
		"other version":              writeRelease(t, other, sums(other)),
		"other architecture":         writeRelease(t, wrongArch, sums(wrongArch)),
	} {
		if checkReleaseFiles(dir, "brine-linux-amd64", "amd64", "v0.1.78", releaseCommit, "0.1.78", binary) == nil {
			t.Fatal("accepted", name)
		}
	}
	stale := HostBinary{Build: upgradeTestBuild, Source: strings.Repeat("3", 40)}
	if checkReleaseFiles(writeRelease(t, good, sums(good)), "brine-linux-amd64", "amd64", "v0.1.78", releaseCommit, "0.1.78", stale) == nil {
		t.Fatal("accepted a binary stamped with another revision")
	}
}

type pathKeyedGH struct {
	versions map[string]string
	checked  []string
}

func (p *pathKeyedGH) RunInput(_ context.Context, c localexec.Command) (localexec.Output, error) {
	p.checked = append(p.checked, c.Path)
	return localexec.Output{Stdout: []byte(p.versions[c.Path])}, nil
}

func TestGHPathFindsUserInstalledCLIAndSkipsOlderCandidate(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-gh")
	nonExec := filepath.Join(dir, "nonexec-gh")
	oldGH := filepath.Join(dir, "old-gh")
	miseGH := filepath.Join(dir, "mise-gh")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{oldGH, miseGH} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o700); err != nil { // #nosec G302 -- Executable test fixture.
			t.Fatal(err)
		}
	}

	runner := &pathKeyedGH{versions: map[string]string{
		oldGH:  "gh version 2.90.0 (2026-01-01)\n",
		miseGH: "gh version 2.106.1 (2026-12-04)\n",
	}}
	client := UpgradeClient{
		Runner:        runner,
		ghSearchPaths: []string{missing, nonExec, oldGH, miseGH},
	}
	got, err := client.gh(t.Context())
	if err != nil || got != miseGH {
		t.Fatalf("gh() = (%q, %v), want (%q, nil)", got, err, miseGH)
	}
	if !slices.Equal(runner.checked, []string{oldGH, miseGH}) {
		t.Fatalf("checked = %v, want [%s %s]", runner.checked, oldGH, miseGH)
	}

	onlyOld := UpgradeClient{Runner: runner, ghSearchPaths: []string{oldGH}}
	_, err = onlyOld.gh(t.Context())
	if !result.HasCode(err, result.DependencyMissing) || errors.Unwrap(err) == nil || !strings.Contains(errors.Unwrap(err).Error(), "2.90.0") {
		t.Fatalf("onlyOld err = %v (cause %v), want dependency_missing naming 2.90.0", err, errors.Unwrap(err))
	}

	none := UpgradeClient{Runner: runner, ghSearchPaths: []string{missing, nonExec}}
	_, err = none.gh(t.Context())
	if !result.HasCode(err, result.DependencyMissing) || errors.Unwrap(err) == nil || !strings.Contains(errors.Unwrap(err).Error(), "GitHub CLI") {
		t.Fatalf("none err = %v (cause %v), want dependency_missing naming GitHub CLI", err, errors.Unwrap(err))
	}
}

func TestDefaultGHCandidatesReadsPasswdAndIgnoresAmbientHOME(t *testing.T) {
	t.Setenv("HOME", "/tmp/poisoned-ambient-home")
	t.Setenv("USER", "poisoned")

	passwd := filepath.Join(t.TempDir(), "passwd")
	content := "# comment\nroot:x:0:0:root:/root:/bin/sh\nalice:x:1000:1000:Alice:/home/alice:/bin/bash\nrel:x:1001:1001:Rel:relative/home:/bin/sh\n"
	if err := os.WriteFile(passwd, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	got := defaultGHCandidatesFrom(passwd, 1000)
	want := []string{
		"/usr/bin/gh",
		"/usr/local/bin/gh",
		"/opt/homebrew/bin/gh",
		"/home/alice/.local/bin/gh",
		"/home/alice/.local/share/mise/shims/gh",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("known uid candidates = %v, want %v", got, want)
	}

	// Missing UID or relative home falls back to system candidates only, never HOME.
	for _, uid := range []int{9999, 1001} {
		gotFallback := defaultGHCandidatesFrom(passwd, uid)
		if !slices.Equal(gotFallback, ghPaths) {
			t.Fatalf("uid %d candidates = %v, want system-only %v", uid, gotFallback, ghPaths)
		}
	}

	// Missing passwd file falls back to system candidates only, never HOME.
	gotMissing := defaultGHCandidatesFrom(filepath.Join(t.TempDir(), "absent"), 1000)
	if !slices.Equal(gotMissing, ghPaths) {
		t.Fatalf("absent passwd candidates = %v, want system-only %v", gotMissing, ghPaths)
	}
}
