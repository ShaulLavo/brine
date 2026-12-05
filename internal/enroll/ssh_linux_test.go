package enroll

import (
	"context"
	"errors"
	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHPolicyAgainstRealOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("keygen unavailable")
	}
	d := t.TempDir()
	key := filepath.Join(d, "hostkey")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("keygen: %v %s", err, out)
	}
	policy := filepath.Join(d, "policy.conf")
	if err := os.WriteFile(policy, []byte(sshPolicy), 0600); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"Match Address 192.0.2.0/24\n AuthorizedKeysFile=.local/keys\n AuthorizedKeysCommand=/fixture\n", "Match User brine\n AuthorizedKeysFile=.config/keys\n AuthorizedKeysCommand=/fixture\n"} {
		included := filepath.Join(d, "later.conf")
		if err := os.WriteFile(included, []byte(branch), 0600); err != nil {
			t.Fatal(err)
		}
		main := []byte("HostKey " + key + "\nUsePAM yes\nPermitUserEnvironment no\nInclude=" + included + "\n")
		path := filepath.Join(d, "main.conf")
		if err := os.WriteFile(path, sshCandidate(main, policy), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sshd, "-t", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("sshd validation: %v %s", err, out)
		}
		original := filepath.Join(d, "original.conf")
		if err := os.WriteFile(original, main, 0600); err != nil {
			t.Fatal(err)
		}
		other := "user=ordinaryfixture,host=remote.example,addr=192.0.2.1,laddr=198.51.100.1,lport=22"
		before, err := exec.Command(sshd, "-T", "-f", original, "-C", other).Output()
		if err != nil {
			t.Fatal(err)
		}
		after, err := exec.Command(sshd, "-T", "-f", path, "-C", other).Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatal("policy changed other-user settings")
		}
		for _, c := range inventory.SSHConnections {
			out, err := exec.Command(sshd, "-T", "-f", path, "-C", c).Output()
			if err != nil {
				t.Fatal(err)
			}
			if err := checkForcedSSH(string(out)); err != nil {
				t.Fatalf("connection %s: %v", c, err)
			}
		}
	}
}
func TestSSHValidationAndReloadRestoration(t *testing.T) {
	for _, stage := range []string{"validation", "promotion", "reload", "unknown"} {
		t.Run(stage, func(t *testing.T) {
			promoted, restored, reloads, pending := false, false, 0, false
			boom := errors.New("failure")
			err := promoteSSH(context.Background(), func(context.Context) error {
				if stage == "validation" {
					return boom
				}
				return nil
			}, func() error {
				promoted = true
				if stage == "promotion" {
					return boom
				}
				return nil
			}, func(context.Context) error {
				reloads++
				if reloads == 1 && stage != "promotion" {
					if stage == "unknown" {
						return &localexec.Error{Kind: localexec.UnknownOutcome}
					}
					return boom
				}
				return nil
			}, func() error { restored = true; return nil }, func(v bool) error { pending = v; return nil })
			if err == nil {
				t.Fatal("failure lost")
			}
			if stage == "validation" && (promoted || restored || reloads != 0 || pending) {
				t.Fatal("invalid configuration touched live SSH")
			}
			if stage == "unknown" {
				if restored || reloads != 1 || !pending {
					t.Fatal("unknown outcome blindly retried")
				}
			} else if stage != "validation" && (!restored || pending || reloads == 0) {
				t.Fatal("original not restored and reloaded")
			}
		})
	}
}
func TestForcedPolicyMissingAndDuplicateFields(t *testing.T) {
	if checkForcedSSH("permituserenvironment no\n") == nil {
		t.Fatal("incomplete settings accepted")
	}
	if checkGlobalSSH(strings.Repeat("permituserenvironment no\n", 2)) == nil {
		t.Fatal("duplicates accepted")
	}
}

func TestPolicyForcesDispatcherForAnyAuthorizationSource(t *testing.T) {
	if !strings.Contains(sshPolicy, "ForceCommand /usr/bin/env BRINE_AUTHENTICATED=deploy /usr/local/bin/brine host serve") {
		t.Fatal("certificate or future authorization could bypass key-local forced command")
	}
}

func TestUnsafeEnvironmentRejectedAgainstRealOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("sshd unavailable")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("keygen unavailable")
	}
	d := t.TempDir()
	key := filepath.Join(d, "hostkey")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	policy := filepath.Join(d, "policy.conf")
	if err := os.WriteFile(policy, []byte(sshPolicy), 0600); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"AcceptEnv *", "AcceptEnv=LD_*", "SetEnv LD_PRELOAD=/fixture", "SetEnv=ENV=/fixture"} {
		path := filepath.Join(d, "main.conf")
		main := []byte("HostKey " + key + "\nPermitUserEnvironment no\nMatch Address 192.0.2.0/24\n" + env + "\n")
		if err := os.WriteFile(path, sshCandidate(main, policy), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sshd, "-t", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		// #nosec G204 -- Test runs the local sshd fixture with typed arguments.
		out, err := exec.Command(sshd, "-T", "-f", path, "-C", inventory.SSHConnections[2]).Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := checkForcedSSH(string(out)); err == nil {
			t.Fatalf("unsafe real sshd environment accepted: %s", env)
		}
	}
}

func TestIncludeNegationAndSourceManifestAgainstRealOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("keygen unavailable")
	}
	d := t.TempDir()
	key := filepath.Join(d, "hostkey")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("keygen %v %s", err, out)
	}
	leaf := filepath.Join(d, "unsafe.conf")
	path := filepath.Join(d, "main")
	if err := os.WriteFile(leaf, []byte("Match Address 203.0.113.0/24\nAcceptEnv LD_PRELOAD\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, include := range []string{filepath.Join(d, "[!x]*.conf"), leaf} {
		if err := os.WriteFile(path, []byte("HostKey "+key+"\nInclude "+include+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(sshd, "-ddd", "-T", "-f", path, "-C", "user=brine,host=fixture,addr=203.0.113.1,laddr=198.51.100.1,lport=22")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("sshd %v %s", err, stderr.String())
		}
		if !strings.Contains(strings.ToLower(string(out)), "acceptenv ld_preload") {
			t.Fatal("sshd did not load unsafe negated-class fixture")
		}
		if err := checkSSHSourceTrace([]string{path, leaf}, stderr.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := (Prober{FS: inventory.HostFS{}}).sshAuditedSources(context.Background(), path); err == nil {
			t.Fatal("unsafe literal or unsupported negated-class accepted")
		}
	}
	if err := os.WriteFile(leaf, []byte("AcceptEnv LANG LC_*\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sources, err := (Prober{FS: inventory.HostFS{}}).sshAuditedSources(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sshd, "-ddd", "-T", "-f", path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if _, err := cmd.Output(); err != nil {
		t.Fatal(err)
	}
	if err := checkSSHSourceTrace(sources, stderr.String()); err != nil {
		t.Fatal(err)
	}
}

// earlierSSHPolicy is the policy enrollment wrote before it set authentication.
func earlierSSHPolicy() string {
	return strings.NewReplacer("    AuthenticationMethods publickey\n", "", "    PubkeyAuthentication yes\n", "", "    PasswordAuthentication no\n", "", "    KbdInteractiveAuthentication no\n", "").Replace(sshPolicy)
}

// Re-running enrollment over an earlier release's record goes through the
// production ssh-policy step: its Check refuses with the drop-in remedy before
// any Apply could rewrite the Brine file.
func TestEnrollmentRefusesPolicyFromEarlierRelease(t *testing.T) {
	earlier := earlierSSHPolicy()
	if earlier == sshPolicy {
		t.Fatal("fixture did not reconstruct the earlier policy")
	}
	h := &host{r: hostRecord{Files: map[string]ownedFile{sshPolicyPath: {Hash: hash([]byte(earlier)), Mode: 0644}}}}
	var step Step
	for _, s := range h.steps() {
		if s.Name == "ssh-policy" {
			step = s
		}
	}
	if step.Check == nil {
		t.Fatal("production ssh-policy step missing")
	}
	applied := false
	step.Apply = func(context.Context) error { applied = true; return nil }
	journal := Journal{Phase: Enrolled, Intents: map[string]bool{"ssh-policy": true}}
	err := Apply(t.Context(), &memoryStore{}, &journal, []Step{step})
	if applied || !errors.Is(err, errStaleSSHPolicy) {
		t.Fatalf("earlier policy not refused with the remedy: applied=%v err=%v", applied, err)
	}
	for _, want := range []string{"key-only", keyOnlyDropIn, "docs/troubleshooting.md", "sshd -t", "reload ssh.service"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("remedy lacks %q: %v", want, err)
		}
	}
	if checkSSHPolicyIntent(hash([]byte(sshPolicy)), hash([]byte(sshPolicy))) != nil {
		t.Fatal("current policy refused")
	}
}

func TestSSHPolicyIsKeyOnlyAgainstRealOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("keygen unavailable")
	}
	d := t.TempDir()
	key := filepath.Join(d, "hostkey")
	// #nosec G204 -- Test invokes system ssh-keygen with typed arguments.
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("keygen: %v %s", err, out)
	}
	policy := filepath.Join(d, "policy.conf")
	if err := os.WriteFile(policy, []byte(sshPolicy), 0600); err != nil {
		t.Fatal(err)
	}
	main := []byte("HostKey " + key + "\nPermitUserEnvironment no\nPasswordAuthentication yes\nKbdInteractiveAuthentication yes\n")
	path := filepath.Join(d, "main.conf")
	if err := os.WriteFile(path, sshCandidate(main, policy), 0600); err != nil {
		t.Fatal(err)
	}
	for _, connection := range inventory.SSHConnections {
		// #nosec G204 -- Test runs the local sshd fixture with typed arguments.
		out, err := exec.Command(sshd, "-T", "-f", path, "-C", connection).Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := checkForcedSSH(string(out)); err != nil {
			t.Fatalf("%s: %v", connection, err)
		}
	}
	// #nosec G204 -- Test runs the local sshd fixture with typed arguments.
	other, err := exec.Command(sshd, "-T", "-f", path, "-C", "user=ordinaryfixture,host=remote.example,addr=192.0.2.1,laddr=198.51.100.1,lport=22").Output()
	if err != nil {
		t.Fatal(err)
	}
	if setting, _ := inventory.SSHKeyOnlyViolation(string(other)); setting == "" {
		t.Fatal("brine policy changed another user's authentication")
	}
}

// An earlier enrollment's policy left authentication unset; the documented
// operator drop-in must make every checked brine login key-only on its own.
func TestDocumentedKeyOnlyDropInFixesEarlierPolicyAgainstRealOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	doc, err := os.ReadFile("../../docs/troubleshooting.md")
	if err != nil {
		t.Fatal(err)
	}
	header := "```sshd_config\n# " + keyOnlyDropIn + "\n"
	start := strings.Index(string(doc), header)
	if start < 0 {
		t.Fatal("troubleshooting guide lacks the key-only drop-in")
	}
	dropIn, _, ok := strings.Cut(string(doc[start+len(header):]), "```")
	if !ok {
		t.Fatal("unterminated drop-in snippet")
	}
	earlier := earlierSSHPolicy()
	d := t.TempDir()
	conf := filepath.Join(d, "sshd_config.d")
	if err := os.Mkdir(conf, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{filepath.Join(conf, "00-brine-brine.conf"): earlier, filepath.Join(conf, filepath.Base(keyOnlyDropIn)): dropIn}
	main := filepath.Join(d, "sshd_config")
	files[main] = "Include " + conf + "/*.conf\nHostKey " + filepath.Join(d, "unreadable") + "\nPermitUserEnvironment no\nPasswordAuthentication yes\nKbdInteractiveAuthentication yes\n"
	for path, data := range files {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, connection := range inventory.SSHConnections {
		// #nosec G204 -- Test runs the local sshd fixture with typed arguments.
		out, err := exec.Command(sshd, "-G", "-T", "-f", main, "-C", connection).Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := checkForcedSSH(string(out)); err != nil {
			t.Fatalf("%s: %v", connection, err)
		}
	}
}
