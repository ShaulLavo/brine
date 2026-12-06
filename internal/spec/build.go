package spec

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// BuildConfig describes the client-only [build] table in brine.toml.
// Host spec.Parse rejects [build]; clients build, push and rewrite it into a
// digest-pinned image before sending TOML to the host.
type BuildConfig struct {
	Context    string `json:"context"`
	Dockerfile string `json:"dockerfile"`
	Repository string `json:"repository"`
}

// ClientApp is the parsed result of a client-side brine.toml, carrying either a
// digest-pinned image in App.Image or a client-only Build declaration.
type ClientApp struct {
	App   App
	Build *BuildConfig
}

type rawBuild struct {
	Context    any `toml:"context"`
	Dockerfile any `toml:"dockerfile"`
	Repository any `toml:"repository"`
}

type rawClientApp struct {
	rawApp
	Build *rawBuild `toml:"build"`
}

var clientSchemaFields = buildClientSchemaFields()

func buildClientSchemaFields() map[string][]string {
	out := make(map[string][]string, len(schemaFields)+1)
	for k, v := range schemaFields {
		out[k] = slices.Clone(v)
	}
	out["$"] = append(out["$"], "build")
	out["$.build"] = []string{"context", "dockerfile", "repository"}
	return out
}

// ParseClient parses a client-side brine.toml that may declare either a
// digest-pinned image or a client-only [build] table. Host code must call Parse.
func ParseClient(data []byte) (ClientApp, error) {
	if len(data) > 1<<20 {
		return ClientApp{}, refusal("spec.too_large", "$", "app definition exceeds 1 MiB")
	}
	var raw rawClientApp
	err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&raw)
	if err != nil {
		var unknown *toml.StrictMissingError
		if errors.As(err, &unknown) && len(unknown.Errors) > 0 {
			return ClientApp{}, refusal("spec.unknown_field", clientUnknownPath(unknown.Errors[0].Key()), "unsupported field")
		}
		return ClientApp{}, refusal("spec.invalid_toml", "$", "invalid TOML syntax, duplicate key, or table shape")
	}
	var keys map[string]any
	if err := toml.Unmarshal(data, &keys); err != nil {
		return ClientApp{}, refusal("spec.invalid_toml", "$", "invalid TOML document")
	}
	if err := exactFieldsWith(keys, "$", clientSchemaFields); err != nil {
		return ClientApp{}, err
	}
	if raw.Image != nil && raw.Build != nil {
		return ClientApp{}, refusal("spec.conflict", "build", "image and build are mutually exclusive")
	}
	if raw.Build == nil {
		app, err := Parse(data)
		if err != nil {
			return ClientApp{}, err
		}
		return ClientApp{App: app}, nil
	}
	if _, ok := keys["build"].(map[string]any); !ok {
		return ClientApp{}, refusal("spec.invalid_type", "build", "expected a table")
	}
	buildCfg, err := validateBuild(raw.Build)
	if err != nil {
		return ClientApp{}, err
	}
	placeholder := buildCfg.Repository + "@sha256:" + strings.Repeat("0", 64)
	wire, err := rewriteBuildTOML(keys, placeholder)
	if err != nil {
		return ClientApp{}, err
	}
	app, err := Parse(wire)
	if err != nil {
		return ClientApp{}, err
	}
	app.Image = ""
	return ClientApp{App: app, Build: &buildCfg}, nil
}

// ParseClientFile parses a client-side brine.toml and resolves declared
// schema_files and files relative to filename on disk without invoking git or Podman.
func ParseClientFile(ctx context.Context, filename string, raw []byte) (ClientApp, error) {
	parsed, err := ParseClient(raw)
	if err != nil {
		return ClientApp{}, err
	}
	if err := resolveClientArtifacts(ctx, filename, &parsed.App); err != nil {
		return ClientApp{}, err
	}
	return parsed, nil
}

// RewriteBuildImage produces wire TOML from a [build] brine.toml by removing
// [build] and setting image to the digest-pinned reference without modifying any
// file on disk. The returned bytes always pass host spec.Parse.
func RewriteBuildImage(raw []byte, pinnedImage string) ([]byte, error) {
	parsed, err := ParseClient(raw)
	if err != nil {
		return nil, err
	}
	if parsed.Build == nil {
		return nil, refusal("spec.required", "build", "build table is required to rewrite image")
	}
	normalized, ok := imageReference(pinnedImage)
	if !ok {
		return nil, refusal("spec.invalid_image", "image", "expected an explicit OCI registry and repository pinned to a sha256 digest")
	}
	if !strings.HasPrefix(normalized, parsed.Build.Repository+"@sha256:") {
		return nil, refusal("spec.invalid_image", "image", "pinned image repository must match build.repository")
	}
	var keys map[string]any
	if err := toml.Unmarshal(raw, &keys); err != nil {
		return nil, refusal("spec.invalid_toml", "$", "invalid TOML document")
	}
	wire, err := rewriteBuildTOML(keys, normalized)
	if err != nil {
		return nil, err
	}
	if _, err := Parse(wire); err != nil {
		return nil, err
	}
	return wire, nil
}

func rewriteBuildTOML(keys map[string]any, pinnedImage string) ([]byte, error) {
	rewritten := maps.Clone(keys)
	delete(rewritten, "build")
	rewritten["image"] = pinnedImage
	wire, err := toml.Marshal(rewritten)
	if err != nil {
		return nil, refusal("spec.invalid_toml", "$", "could not encode rewritten app spec")
	}
	return wire, nil
}

func clientUnknownPath(key toml.Key) string {
	if len(key) > 1 && key[0] == "build" {
		return "$.build.[unknown]"
	}
	return unknownPath(key)
}

func validateBuild(raw *rawBuild) (BuildConfig, error) {
	repo, err := text(raw.Repository, "build.repository")
	if err != nil {
		return BuildConfig{}, err
	}
	if !validBuildRepository(repo) {
		return BuildConfig{}, refusal("spec.invalid_build", "build.repository", "expected a lowercase OCI registry and repository without tag, digest, scheme, or credentials")
	}
	contextDir := "."
	if raw.Context != nil {
		s, err := text(raw.Context, "build.context")
		if err != nil {
			return BuildConfig{}, err
		}
		if !validBuildContext(s) {
			return BuildConfig{}, refusal("spec.invalid_build", "build.context", "expected a clean relative path inside the brine.toml directory")
		}
		contextDir = s
	}
	dockerfile := "Dockerfile"
	if raw.Dockerfile != nil {
		s, err := text(raw.Dockerfile, "build.dockerfile")
		if err != nil {
			return BuildConfig{}, err
		}
		if !validBuildDockerfile(s) {
			return BuildConfig{}, refusal("spec.invalid_build", "build.dockerfile", "expected a clean relative file path inside the brine.toml directory")
		}
		dockerfile = s
	}
	return BuildConfig{Context: contextDir, Dockerfile: dockerfile, Repository: repo}, nil
}

func validBuildContext(p string) bool {
	return validSchemaPath(p) && !strings.ContainsFunc(p, unicode.IsControl)
}

func validBuildDockerfile(p string) bool {
	return p != "." && validBuildContext(p)
}

func validBuildRepository(s string) bool {
	if s == "" || s != strings.ToLower(s) || !isASCII(s) || strings.Contains(s, "://") {
		return false
	}
	if strings.ContainsAny(s, "@") || strings.ContainsFunc(s, isControlOrSpace) {
		return false
	}
	slash := strings.IndexByte(s, '/')
	if slash < 1 {
		return false
	}
	registry, repo := s[:slash], s[slash+1:]
	if !validRegistryHost(registry) {
		return false
	}
	if repo == "" || len(repo) > 255 || strings.ContainsRune(repo, ':') {
		return false
	}
	for _, component := range strings.Split(repo, "/") {
		if !repositoryPart.MatchString(component) {
			return false
		}
	}
	return true
}

func validRegistryHost(registry string) bool {
	if colon := strings.LastIndexByte(registry, ':'); colon >= 0 {
		p := registry[colon+1:]
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
			return false
		}
		registry = registry[:colon]
	}
	return validDomain(registry)
}

func isControlOrSpace(r rune) bool {
	return unicode.IsControl(r) || unicode.IsSpace(r)
}
