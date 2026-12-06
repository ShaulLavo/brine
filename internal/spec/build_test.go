package spec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseClientBuildValidAndHostRejects(t *testing.T) {
	raw := []byte(`schema_version = 1
name = "maple"
container_port = 3000
domains = ["maple.example.com"]

[build]
context = "services/api"
dockerfile = "docker/api.Dockerfile"
repository = "ghcr.io/example/maple"
`)
	// Host spec.Parse must strictly reject [build].
	if _, err := Parse(raw); err == nil {
		t.Fatal("host spec.Parse accepted [build]")
	} else {
		var se *Error
		if !errors.As(err, &se) || se.Code != "spec.unknown_field" {
			t.Fatalf("host spec.Parse error = %v, want spec.unknown_field", err)
		}
	}

	// Client parser accepts [build].
	parsed, err := ParseClient(raw)
	if err != nil {
		t.Fatalf("ParseClient failed: %v", err)
	}
	if parsed.Build == nil {
		t.Fatal("expected BuildConfig")
	}
	if parsed.Build.Context != "services/api" || parsed.Build.Dockerfile != "docker/api.Dockerfile" || parsed.Build.Repository != "ghcr.io/example/maple" {
		t.Fatalf("unexpected BuildConfig: %+v", parsed.Build)
	}
	if parsed.App.Image != "" {
		t.Fatalf("expected empty App.Image before build, got %q", parsed.App.Image)
	}
	if parsed.App.Name != "maple" || parsed.App.ContainerPort != 3000 {
		t.Fatalf("unexpected App fields: %+v", parsed.App)
	}
}

func TestParseClientBuildDefaults(t *testing.T) {
	raw := []byte(`schema_version = 1
name = "hello"
container_port = 8080
domains = ["hello.example.com"]

[build]
repository = "registry.example.com:5000/team/sub/hello"
`)
	parsed, err := ParseClient(raw)
	if err != nil {
		t.Fatalf("ParseClient failed: %v", err)
	}
	if parsed.Build == nil {
		t.Fatal("expected BuildConfig")
	}
	if parsed.Build.Context != "." || parsed.Build.Dockerfile != "Dockerfile" {
		t.Fatalf("unexpected defaults: %+v", parsed.Build)
	}
	if parsed.Build.Repository != "registry.example.com:5000/team/sub/hello" {
		t.Fatalf("unexpected repository: %q", parsed.Build.Repository)
	}
}

func TestParseClientBuildValidationErrors(t *testing.T) {
	digestRef := "ghcr.io/example/app@sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name      string
		toml      string
		wantCode  string
		wantField string
	}{
		{
			name: "both image and build",
			toml: `schema_version = 1
name = "app"
image = "` + digestRef + `"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.conflict",
			wantField: "build",
		},
		{
			name: "neither image nor build",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
`,
			wantCode:  "spec.required",
			wantField: "image",
		},
		{
			name: "missing repository",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
context = "."
`,
			wantCode:  "spec.required",
			wantField: "build.repository",
		},
		{
			name: "repository with tag",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "ghcr.io/example/app:latest"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository with digest",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "` + digestRef + `"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository uppercase",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "ghcr.io/Example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository with scheme",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "https://ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository with credentials",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "user:pass@ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository with whitespace",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "ghcr.io/example/app "
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "repository without registry domain",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.repository",
		},
		{
			name: "context traversal",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
context = "../escape"
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.context",
		},
		{
			name: "context absolute",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
context = "/etc"
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.context",
		},
		{
			name: "context control char",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
context = "app\u0007dir"
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.context",
		},
		{
			name: "dockerfile traversal",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
dockerfile = "../Dockerfile"
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.dockerfile",
		},
		{
			name: "dockerfile absolute",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
dockerfile = "/Dockerfile"
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.dockerfile",
		},
		{
			name: "dockerfile dot",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
dockerfile = "."
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.invalid_build",
			wantField: "build.dockerfile",
		},
		{
			name: "unknown build field",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
repository = "ghcr.io/example/app"
target = "prod"
`,
			wantCode:  "spec.unknown_field",
			wantField: "$.build.[unknown]",
		},
		{
			name: "case alias in build table",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[build]
Repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.unknown_field",
			wantField: "$.build.[unknown]",
		},
		{
			name: "case alias table name",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
[Build]
repository = "ghcr.io/example/app"
`,
			wantCode:  "spec.unknown_field",
			wantField: "$.[unknown]",
		},
		{
			name: "build wrong type",
			toml: `schema_version = 1
name = "app"
container_port = 3000
domains = ["app.example.com"]
build = "bad"
`,
			wantCode:  "spec.invalid_toml",
			wantField: "$",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertParseClientBuildError(t, tc.toml, tc.wantCode, tc.wantField)
		})
	}
}

func assertParseClientBuildError(t *testing.T, input, wantCode, wantField string) {
	t.Helper()
	_, err := ParseClient([]byte(input))
	if err == nil {
		t.Fatalf("expected error %s at %s, got nil", wantCode, wantField)
	}
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *spec.Error, got %T: %v", err, err)
	}
	if se.Code != wantCode || se.Field != wantField {
		t.Fatalf("got (%s, %s), want (%s, %s): %s", se.Code, se.Field, wantCode, wantField, se.Message)
	}
}

func TestRewriteBuildImagePreservesFieldsFilesSchemasAndDiskFile(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "brine.toml")
	raw := []byte(`schema_version = 1
name = "maple"
container_port = 3000
domains = ["maple.example.com"]

[build]
context = "."
dockerfile = "Dockerfile"
repository = "ghcr.io/example/maple"

[health]
path = "/healthz"
expected_status = 200
startup_deadline_seconds = 45
timeout_seconds = 5

[resources]
memory_mb = 512
pids_limit = 128

[runtime]
uid = 10001
gid = 10001

[environment]
APP_ENV = "production"

[secrets]
API_TOKEN = "maple-token"

[udp]
container_port = 7777
exposure = "public"

[[files]]
path = "/etc/maple/config.json"
source = "config.json"

[[databases]]
name = "main"
persistent_root = "/srv/brine-data"
mount_path = "/data"
filename = "main.db"
backup_destination = "primary"
schema = "schema.sql"
marker = "maple-v1"
`)
	if err := os.WriteFile(specPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"mode":"live"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.sql"), []byte("CREATE TABLE items(id INTEGER PRIMARY KEY);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	origSum := sha256.Sum256(raw)

	pinned := "ghcr.io/example/maple@sha256:" + strings.Repeat("b", 64)
	wire, err := RewriteBuildImage(raw, pinned)
	if err != nil {
		t.Fatalf("RewriteBuildImage failed: %v", err)
	}
	if bytes.Contains(wire, []byte("[build]")) {
		t.Fatalf("wire TOML still contains [build]:\n%s", wire)
	}
	// Host spec.Parse must accept the rewritten wire TOML.
	hostApp, err := Parse(wire)
	if err != nil {
		t.Fatalf("host spec.Parse rejected rewritten wire TOML: %v\n%s", err, wire)
	}
	if string(hostApp.Image) != pinned {
		t.Fatalf("Image = %q, want %q", hostApp.Image, pinned)
	}
	if hostApp.Health.Path != "/healthz" || hostApp.Resources == nil || hostApp.Resources.MemoryMB != 512 || hostApp.Environment["APP_ENV"] != "production" {
		t.Fatalf("rewritten fields lost: %+v", hostApp)
	}
	// Client file and schema resolution still resolves against original specPath on disk.
	resolved, err := ParseFile(context.Background(), specPath, wire)
	if err != nil {
		t.Fatalf("ParseFile on rewritten wire TOML failed: %v", err)
	}
	if len(resolved.Files) != 1 || string(resolved.Files[0].Content) != `{"mode":"live"}` {
		t.Fatalf("files not resolved against disk path: %+v", resolved.Files)
	}
	if len(resolved.SchemaArtifacts) != 1 || len(resolved.Initializers) != 1 {
		t.Fatalf("schema files not resolved against disk path: artifacts=%d initializers=%d", len(resolved.SchemaArtifacts), len(resolved.Initializers))
	}
	// Disk brine.toml must be untouched.
	afterDisk, err := os.ReadFile(specPath) // #nosec G304 -- Test-owned fixture file in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterDisk) != origSum {
		t.Fatal("brine.toml on disk was modified")
	}

	// Reject mismatched repository or bad digest.
	if _, err := RewriteBuildImage(raw, "ghcr.io/other/maple@sha256:"+strings.Repeat("b", 64)); err == nil {
		t.Fatal("expected error for mismatched repository")
	}
	if _, err := RewriteBuildImage(raw, "ghcr.io/example/maple:latest"); err == nil {
		t.Fatal("expected error for tag instead of digest")
	}
}
