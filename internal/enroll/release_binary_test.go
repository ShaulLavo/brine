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
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

const releaseCommit = "1111111111111111111111111111111111111111"

func releaseIdentity(revision string) buildsource.Identity {
	source := "0.1.78+" + revision
	return buildsource.Identity{Version: "0.1.78", Source: &source, Revision: &revision}
}

// fakeGH answers the GitHub CLI calls releaseBinary makes and records them.
type fakeGH struct {
	commit    string
	refuse    string // file name whose attestation fails
	calls     [][]string
	assetData []byte
}

func (f *fakeGH) RunInput(_ context.Context, c localexec.Command) (localexec.Output, error) {
	f.calls = append(f.calls, c.Args)
	switch {
	case c.Args[0] == "release":
		dir := c.Args[slices.Index(c.Args, "--dir")+1]
		for name, data := range map[string][]byte{"brine-linux-amd64": f.assetData, "receipt.json": []byte("{}"), "SHA256SUMS": nil} {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				return localexec.Output{}, err
			}
		}
	case c.Args[0] == "api":
		return localexec.Output{Stdout: []byte(f.commit + "\n")}, nil
	case c.Args[0] == "attestation" && filepath.Base(c.Args[2]) == f.refuse:
		return localexec.Output{Stderr: []byte("no matching attestation")}, errors.New("exit status 1")
	}
	return localexec.Output{}, nil
}

func TestReleaseBinaryVerifiesProvenanceOfEveryFile(t *testing.T) {
	gh := &fakeGH{commit: releaseCommit, assetData: []byte("not an executable")}
	client := UpgradeClient{Runner: gh, Release: releaseIdentity(releaseCommit), GH: "gh"}
	_, err := client.releaseBinary(t.Context(), "amd64")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal("an unreadable asset must be refused after verification", err)
	}
	attest := "--repo ShaulLavo/brine --signer-workflow ShaulLavo/brine/.github/workflows/ci.yml --source-ref refs/heads/main --source-digest " + releaseCommit
	want := []string{
		"release download v0.1.78 --repo ShaulLavo/brine --dir DIR --pattern brine-linux-amd64 --pattern receipt.json --pattern SHA256SUMS",
		"api repos/ShaulLavo/brine/commits/v0.1.78 --jq .sha",
		"attestation verify DIR/brine-linux-amd64 " + attest,
		"attestation verify DIR/receipt.json " + attest,
		"attestation verify DIR/SHA256SUMS " + attest,
	}
	dir := gh.calls[0][slices.Index(gh.calls[0], "--dir")+1]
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

func TestReleaseBinaryRefusals(t *testing.T) {
	tests := []struct {
		name    string
		release buildsource.Identity
		gh      fakeGH
		calls   int
	}{
		{"client is not a release build", buildsource.Identity{Version: "0.1.78", Modified: true}, fakeGH{commit: releaseCommit}, 0},
		{"tag names another commit", releaseIdentity(releaseCommit), fakeGH{commit: strings.Repeat("2", 40)}, 2},
		{"receipt provenance fails", releaseIdentity(releaseCommit), fakeGH{commit: releaseCommit, refuse: "receipt.json"}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := UpgradeClient{Runner: &tt.gh, Release: tt.release, GH: "gh"}
			_, err := client.releaseBinary(t.Context(), "amd64")
			var domain *result.Error
			if !errors.As(err, &domain) || domain.Code() != result.InvalidUsage || len(tt.gh.calls) != tt.calls {
				t.Fatal(err, tt.gh.calls)
			}
		})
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
