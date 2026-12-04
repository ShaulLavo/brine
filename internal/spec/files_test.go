package spec

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fileSpec(t *testing.T, entries ...[2]string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw = append(raw, []byte("\n[[files]]\npath=\""+e[0]+"\"\nsource=\""+e[1]+"\"\n")...)
	}
	return raw
}

func writeSource(t *testing.T, root, name string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func specCode(err error) string {
	var refusal *Error
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

func TestFilesClientReadAndHostResolve(t *testing.T) {
	root := t.TempDir()
	writeSource(t, root, "relay.json", []byte(`{"listen":{"port":8787}}`))
	writeSource(t, root, "conf/b.txt", []byte{})
	raw := fileSpec(t, [2]string{"/etc/waffle-relay/relay.json", "relay.json"}, [2]string{"/etc/app/b.txt", "conf/b.txt"})
	client, err := ParseFile(t.Context(), filepath.Join(root, "brine.toml"), raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(client.Files) != 2 || client.Files[0].Path != "/etc/app/b.txt" || client.Files[1].SHA256 != fileDigest([]byte(`{"listen":{"port":8787}}`)) {
		t.Fatalf("client files: %+v", client.Files)
	}
	host, err := Parse(raw)
	if err != nil || host.Files[0].Content != nil || host.Files[0].SHA256 != "" {
		t.Fatalf("host parse must not read sources: %+v %v", host.Files, err)
	}
	if err := host.ResolveFiles(client.DeliveredFiles()); err != nil {
		t.Fatal(err)
	}
	for i := range host.Files {
		if host.Files[i].SHA256 != client.Files[i].SHA256 || !bytes.Equal(host.Files[i].Content, client.Files[i].Content) {
			t.Fatalf("host resolved %+v, client %+v", host.Files[i], client.Files[i])
		}
	}
	if err := ValidateFiles(host.Files, nil); err != nil {
		t.Fatal(err)
	}
}

func TestFilesHostResolveRefusesMismatch(t *testing.T) {
	raw := fileSpec(t, [2]string{"/etc/a.json", "a.json"})
	cases := map[string][]DeliveredFile{
		"missing":   {},
		"extra":     {{Path: "/etc/a.json", Content: []byte("{}")}, {Path: "/etc/b.json", Content: []byte("{}")}},
		"other":     {{Path: "/etc/b.json", Content: []byte("{}")}},
		"duplicate": {{Path: "/etc/a.json", Content: []byte("{}")}, {Path: "/etc/a.json", Content: []byte("{}")}},
		"too large": {{Path: "/etc/a.json", Content: make([]byte, MaxFileBytes+1)}},
		"key":       {{Path: "/etc/a.json", Content: []byte("-----BEGIN EC PRIVATE KEY-----\nabc\n")}},
	}
	for name, delivered := range cases {
		t.Run(name, func(t *testing.T) {
			app, err := Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := app.ResolveFiles(delivered); err == nil {
				t.Fatal("accepted mismatched delivery")
			}
		})
	}
}

func TestFilesPathRefusals(t *testing.T) {
	for _, target := range []string{"", "relative/path", "/", "/etc/../passwd", "/etc/./a", "/etc//a", "/etc/a/", "/etc/a b", "/etc/a:b", "/etc/a,ro", "/etc/%h", "/etc/$x", "/proc/self", "/sys", "/dev/null", "/run/secrets/token", "/etc/hosts", "/etc/resolv.conf", "/etc/hostname", "/run/.containerenv", "/" + strings.Repeat("a", 1100)} {
		if _, err := Parse(fileSpec(t, [2]string{target, "a.json"})); specCode(err) != "spec.invalid_file" {
			t.Fatalf("path %q: %v", target, err)
		}
	}
	for _, source := range []string{"", "/etc/a.json", "../a.json", "a/../b.json", "a\\b.json"} {
		if _, err := Parse(fileSpec(t, [2]string{"/etc/a.json", source})); specCode(err) != "spec.invalid_file" {
			t.Fatalf("source %q: %v", source, err)
		}
	}
	for _, pair := range [][2][2]string{
		{{"/etc/a", "a"}, {"/etc/a", "b"}},
		{{"/etc/a", "a"}, {"/etc/a/b", "b"}},
	} {
		if _, err := Parse(fileSpec(t, pair[0], pair[1])); specCode(err) != "spec.invalid_file" {
			t.Fatalf("overlap %v: %v", pair, err)
		}
	}
	many := make([][2]string, MaxFiles+1)
	for i := range many {
		many[i] = [2]string{"/etc/f" + strings.Repeat("x", i), "a"}
	}
	if _, err := Parse(fileSpec(t, many...)); specCode(err) != "spec.invalid_file" {
		t.Fatalf("accepted too many files: %v", err)
	}
	if _, err := Parse(append(fileSpec(t), []byte("\n[[files]]\npath=\"/etc/a\"\nsource=\"a\"\nmode=\"0600\"\n")...)); specCode(err) != "spec.unknown_field" {
		t.Fatalf("accepted unknown file field: %v", err)
	}
}

func TestFilesRefuseDatabaseMountOverlap(t *testing.T) {
	for _, target := range []string{"/data", "/data/app.json"} {
		raw := persistentSpec(t) + "\n[[files]]\npath=\"" + target + "\"\nsource=\"a\"\n"
		if _, err := Parse([]byte(raw)); specCode(err) != "spec.invalid_file" {
			t.Fatalf("path %q overlapping /data: %v", target, err)
		}
	}
	raw := persistentSpec(t) + "\n[[files]]\npath=\"/etc/app.json\"\nsource=\"a\"\n"
	if _, err := Parse([]byte(raw)); err != nil {
		t.Fatalf("refused disjoint path: %v", err)
	}
}

func TestFilesClientReadRefusals(t *testing.T) {
	raw := fileSpec(t, [2]string{"/etc/a.json", "a.json"})
	t.Run("missing", func(t *testing.T) {
		if _, err := ParseFile(t.Context(), filepath.Join(t.TempDir(), "brine.toml"), raw); specCode(err) != "spec.file_source" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		writeSource(t, outside, "a.json", []byte("{}"))
		if err := os.Symlink(filepath.Join(outside, "a.json"), filepath.Join(root, "a.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseFile(t.Context(), filepath.Join(root, "brine.toml"), raw); specCode(err) != "spec.file_source" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("too large", func(t *testing.T) {
		root := t.TempDir()
		writeSource(t, root, "a.json", make([]byte, MaxFileBytes+1))
		if _, err := ParseFile(t.Context(), filepath.Join(root, "brine.toml"), raw); specCode(err) != "spec.file_source" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("total", func(t *testing.T) {
		root := t.TempDir()
		entries := [][2]string{}
		for _, name := range []string{"a", "b", "c"} {
			writeSource(t, root, name, make([]byte, MaxFileBytes))
			entries = append(entries, [2]string{"/etc/" + name, name})
		}
		if _, err := ParseFile(t.Context(), filepath.Join(root, "brine.toml"), fileSpec(t, entries...)); specCode(err) != "spec.file_too_large" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("private key", func(t *testing.T) {
		root := t.TempDir()
		writeSource(t, root, "a.json", []byte("-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----\n"))
		if _, err := ParseFile(t.Context(), filepath.Join(root, "brine.toml"), raw); specCode(err) != "spec.file_secret" {
			t.Fatalf("got %v", err)
		}
	})
}

func TestValidateFilesRefusesForgedDigest(t *testing.T) {
	files := []File{{Path: "/etc/a.json", SHA256: fileDigest([]byte("{}")), Content: []byte("{ }")}}
	if ValidateFiles(files, nil) == nil {
		t.Fatal("accepted digest that does not match content")
	}
	files[0].Content = []byte("{}")
	if err := ValidateFiles(files, nil); err != nil {
		t.Fatal(err)
	}
}
