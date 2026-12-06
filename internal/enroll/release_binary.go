package enroll

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

// ReleaseRepository publishes Brine's release binaries.
const ReleaseRepository = "ShaulLavo/brine"

const (
	// releaseHost is pinned on every gh call, so a gh configured for another
	// GitHub instance never answers for Brine's releases.
	releaseHost = "github.com"
	// releaseSigner is the exact certificate identity of ci.yml on main. gh
	// up to 2.101.0 could match --signer-workflow against another workflow
	// of the same repository (GHSA-wjmr-j3rp-mh2g).
	releaseSigner  = "https://" + releaseHost + "/" + ReleaseRepository + "/.github/workflows/ci.yml@refs/heads/main"
	releaseTimeout = 5 * time.Minute
)

// minGH is the oldest GitHub CLI whose attestation checks Brine relies on.
var minGH = [3]int{2, 102, 0}

var ghVersion = regexp.MustCompile(`^gh version ([0-9]+)\.([0-9]+)\.([0-9]+)[ \n]`)

// ghPaths are the fixed system places a GitHub CLI install lives; PATH is never searched.
var ghPaths = []string{"/usr/bin/gh", "/usr/local/bin/gh", "/opt/homebrew/bin/gh"}

// ghUserRelPaths are fixed user-owned install locations resolved under the
// current UID's /etc/passwd home directory (ambient HOME is never consulted).
var ghUserRelPaths = []string{".local/bin/gh", ".local/share/mise/shims/gh"}

const passwdFile = "/etc/passwd"

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (c UpgradeClient) gh(ctx context.Context) (string, error) {
	if c.GH != "" {
		if err := c.checkGHVersion(ctx, c.GH); err != nil {
			return "", result.New(result.DependencyMissing, err)
		}
		return c.GH, nil
	}
	return c.findCompatibleGH(ctx, c.ghCandidates())
}

func (c UpgradeClient) findCompatibleGH(ctx context.Context, candidates []string) (string, error) {
	var firstVersionErr error
	for _, path := range candidates {
		if !isExecutableFile(path) {
			continue
		}
		err := c.checkGHVersion(ctx, path)
		if err == nil {
			return path, nil
		}
		if firstVersionErr == nil {
			firstVersionErr = err
		}
	}
	if firstVersionErr != nil {
		return "", result.New(result.DependencyMissing, firstVersionErr)
	}
	return "", result.New(result.DependencyMissing, errors.New("downloading the release host binary needs the GitHub CLI (gh); install and log in to it, or pass --host-binary"))
}

func (c UpgradeClient) ghCandidates() []string {
	if len(c.ghSearchPaths) > 0 {
		return c.ghSearchPaths
	}
	return defaultGHCandidatesFrom(passwdFile, os.Getuid())
}

func defaultGHCandidatesFrom(passwdPath string, uid int) []string {
	candidates := make([]string, 0, len(ghPaths)+len(ghUserRelPaths))
	candidates = append(candidates, ghPaths...)
	home, ok := accountHomeDir(passwdPath, uid)
	if !ok {
		return candidates
	}
	for _, rel := range ghUserRelPaths {
		candidates = append(candidates, filepath.Join(home, filepath.FromSlash(rel)))
	}
	return candidates
}

// accountHomeDir reads the current UID's home directory directly from the
// system passwd file so ambient HOME and USER can never influence gh lookup.
func accountHomeDir(passwdPath string, uid int) (string, bool) {
	f, err := os.Open(passwdPath) // #nosec G304 -- System passwd path or test fixture.
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	uidStr := strconv.Itoa(uid)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if home, ok := parsePasswdHome(scanner.Text(), uidStr); ok {
			return home, true
		}
	}
	return "", false
}

func parsePasswdHome(line, uidStr string) (string, bool) {
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false
	}
	fields := strings.Split(line, ":")
	if len(fields) < 6 || fields[2] != uidStr {
		return "", false
	}
	home := fields[5]
	if !filepath.IsAbs(home) {
		return "", false
	}
	return filepath.Clean(home), true
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// checkGHVersion refuses a GitHub CLI older than minGH.
func (c UpgradeClient) checkGHVersion(ctx context.Context, gh string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := c.runner().RunInput(ctx, localexec.Command{Path: gh, Args: []string{"--version"}, OutputLimit: 4 << 10})
	if err != nil {
		return errors.Join(errors.New("gh --version failed"), err)
	}
	match := ghVersion.FindSubmatch(out.Stdout)
	if match == nil {
		return errors.New("gh --version printed no version")
	}
	var version [3]int
	for i := range version {
		n, err := strconv.Atoi(string(match[i+1]))
		if err != nil {
			return errors.New("gh --version printed an unreadable version")
		}
		version[i] = n
	}
	if slices.Compare(version[:], minGH[:]) < 0 {
		return fmt.Errorf("gh %d.%d.%d is older than %d.%d.%d, whose attestation checks this needs; update gh or pass --host-binary", version[0], version[1], version[2], minGH[0], minGH[1], minGH[2])
	}
	return nil
}

func (c UpgradeClient) runGH(ctx context.Context, gh string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	out, err := c.runner().RunInput(ctx, localexec.Command{Path: gh, Args: args, OutputLimit: 1 << 20, StderrTail: true})
	if err != nil {
		return nil, errors.Join(errors.New("gh "+args[0]+" "+args[1]+" failed"), err, errors.New(strings.TrimSpace(string(boundedTail(out.Stderr)))))
	}
	return out.Stdout, nil
}

func boundedTail(raw []byte) []byte {
	if len(raw) > 2048 {
		return raw[len(raw)-2048:]
	}
	return raw
}

// releaseBinary downloads the Linux host binary of this client's own release
// for arch and verifies it the way docs/releases.md tells operators to: GitHub
// build provenance from ci.yml on main at the tag's commit for every file, then
// SHA256SUMS, the receipt and the binary's own source stamp.
func (c UpgradeClient) releaseBinary(ctx context.Context, arch string) (HostBinary, error) {
	release := c.Release
	if release.Source == nil || release.Revision == nil {
		return HostBinary{}, result.New(result.InvalidUsage, errors.New("this client is not a release build ("+release.Unclaimed()+"); pass --host-binary"))
	}
	gh, err := c.gh(ctx)
	if err != nil {
		return HostBinary{}, err
	}
	dir, err := os.MkdirTemp("", "brine-release-")
	if err != nil {
		return HostBinary{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	tag := "v" + release.Version
	asset := "brine-linux-" + arch
	unavailable := func(err error) (HostBinary, error) {
		return HostBinary{}, result.New(result.DependencyMissing, errors.Join(errors.New("release "+tag+" host binary unavailable; pass --host-binary"), err))
	}
	if _, err := c.runGH(ctx, gh, "release", "download", tag, "--repo", releaseHost+"/"+ReleaseRepository, "--dir", dir, "--pattern", asset, "--pattern", "receipt.json", "--pattern", "SHA256SUMS"); err != nil {
		return unavailable(err)
	}
	out, err := c.runGH(ctx, gh, "api", "--hostname", releaseHost, "repos/"+ReleaseRepository+"/commits/refs/tags/"+tag, "--jq", ".sha")
	if err != nil {
		return unavailable(err)
	}
	commit := strings.TrimSpace(string(out))
	if !commitSHA.MatchString(commit) || commit != *release.Revision {
		return HostBinary{}, result.New(result.InvalidUsage, errors.New("release "+tag+" does not point at this client's revision; pass --host-binary"))
	}
	for _, name := range []string{asset, "receipt.json", "SHA256SUMS"} {
		if _, err := c.runGH(ctx, gh, "attestation", "verify", filepath.Join(dir, name), "--repo", ReleaseRepository, "--hostname", releaseHost, "--cert-identity", releaseSigner, "--deny-self-hosted-runners", "--source-ref", "refs/heads/main", "--source-digest", commit); err != nil {
			return HostBinary{}, result.New(result.InvalidUsage, errors.Join(errors.New("release "+name+" provenance did not verify"), err))
		}
	}
	binary, err := ReadHostBinary(filepath.Join(dir, asset))
	if err != nil {
		return HostBinary{}, err
	}
	if err := checkReleaseFiles(dir, asset, arch, tag, commit, release.Version, binary); err != nil {
		return HostBinary{}, result.New(result.InvalidUsage, err)
	}
	return binary, nil
}

type releaseReceipt struct {
	SourceHead  string `json:"source_head"`
	Version     string `json:"version"`
	Tag         string `json:"tag"`
	VCSModified bool   `json:"vcs_modified"`
	Artifacts   []struct {
		Name         string `json:"name"`
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		SHA256       string `json:"sha256"`
	} `json:"artifacts"`
}

func checkReleaseFiles(dir, asset, arch, tag, commit, version string, binary HostBinary) error {
	receiptBytes, err := os.ReadFile(filepath.Join(dir, "receipt.json")) // #nosec G304 -- File this client just downloaded into its private temp dir.
	if err != nil {
		return err
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS")) // #nosec G304 -- As above.
	if err != nil {
		return err
	}
	listed := parseSHA256SUMS(sums)
	if listed[asset] != binary.Build || listed["receipt.json"] != buildsource.BytesSHA256(receiptBytes) {
		return errors.New("release files do not match SHA256SUMS")
	}
	var receipt releaseReceipt
	if err := json.Unmarshal(receiptBytes, &receipt); err != nil {
		return err
	}
	if receipt.SourceHead != commit || receipt.Version != version || receipt.Tag != tag || receipt.VCSModified || binary.Source != commit {
		return errors.New("release receipt does not name this client's source")
	}
	for _, artifact := range receipt.Artifacts {
		if artifact.Name == asset && artifact.OS == "linux" && artifact.Architecture == arch && artifact.SHA256 == binary.Build {
			return nil
		}
	}
	return errors.New("release receipt does not list the host binary")
}

func parseSHA256SUMS(raw []byte) map[string]string {
	sums := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		hash, name, ok := strings.Cut(scanner.Text(), "  ")
		if ok && buildHash.MatchString(hash) {
			sums[name] = hash
		}
	}
	return sums
}
