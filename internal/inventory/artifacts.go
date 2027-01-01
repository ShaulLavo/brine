package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/target"
)

var appName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

type appArtifacts struct {
	ready        bool
	runner       bool
	publications map[string]publication
	containers   map[string][]byte
	stems        map[string]string
	committed    map[string]bool
	inactive     map[string]bool
	listing      containerListing
	listingRead  bool
}

// ownsPrefixed reports whether brine-NAME's container, service and listener
// belong to the app whose own name is brine-NAME, and so not to NAME. That app
// must be committed and its marked unit must be the one that creates them.
func (a appArtifacts) ownsPrefixed(name string) bool {
	other := "brine-" + name
	return a.committed[other] && a.stems[other] == other
}

func (c Collector) discoverApps(ctx context.Context, s *target.Snapshot, home string, exists bool, control *target.ControlInventory) appArtifacts {
	if s.Runner.User.Status == target.Unknown {
		return appArtifacts{}
	}
	if !exists {
		s.Apps = target.Known([]target.App{})
		return appArtifacts{}
	}
	byApp, containerData, ok := c.readQuadletDir(ctx, filepath.Join(home, ".config/containers/systemd"))
	if !ok {
		return appArtifacts{}
	}
	runnerIdentity := c.isRunner(ctx, home)
	var secretsByOwner map[string][]target.Secret
	if runnerIdentity {
		out, err := c.probe(ctx, secretOutputLimit, "podman", "--remote=false", "secret", "ls", "--format", "{{.ID}} {{.Name}}")
		if err != nil {
			return appArtifacts{}
		}
		secretsByOwner, ok = indexSecrets(out)
		if !ok {
			return appArtifacts{}
		}
		for owner := range secretsByOwner {
			if _, exists := byApp[owner]; !exists {
				byApp[owner] = []target.Unit{}
			}
		}
	} else if len(byApp) == 0 {
		return appArtifacts{}
	}
	committed := map[string]bool{}
	if control != nil {
		for _, app := range control.Apps {
			committed[app.Name] = app.Status == target.KnownStatus
			if _, exists := byApp[app.Name]; !exists {
				byApp[app.Name] = []target.Unit{}
			}
		}
	}
	apps := make([]target.App, 0, len(byApp))
	stems := map[string]string{}
	for name, units := range byApp {
		sort.Slice(units, func(i, j int) bool { return units[i].Name < units[j].Name })
		app := target.App{
			UDPPublication:    unknown[target.UDPPublication](),
			Name:              name,
			Image:             unknown[target.Image](),
			AllocatedHostPort: unknown[target.Port](),
			QuadletUnits:      target.Known(units),
			Secrets:           unknown[[]target.Secret](),
		}
		if runnerIdentity {
			files := measureFiles(ctx, home, name)
			app.Files = &files
			observed := secretsByOwner[name]
			if observed == nil {
				observed = []target.Secret{}
			}
			app.Secrets = target.Known(observed)
		}
		if stem, eligible := containerStem(units); eligible {
			stems[name] = stem
		}
		apps = append(apps, app)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	s.Apps = target.Known(apps)
	return appArtifacts{
		ready:        true,
		runner:       runnerIdentity,
		publications: map[string]publication{},
		containers:   containerData,
		stems:        stems,
		committed:    committed,
		inactive:     map[string]bool{},
	}
}

func (c Collector) readQuadletDir(ctx context.Context, dir string) (map[string][]target.Unit, map[string][]byte, bool) {
	entries, e := c.FS.ReadDir(ctx, dir)
	if e != nil && !errors.Is(e, fs.ErrNotExist) {
		return nil, nil, false
	}
	if errors.Is(e, fs.ErrNotExist) {
		entries = []fs.DirEntry{}
	}
	byApp := map[string][]target.Unit{}
	containerData := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := filepath.Ext(name)
		if !isQuadletExt(ext) {
			continue
		}
		data, err := c.FS.ReadFile(ctx, filepath.Join(dir, name))
		if err != nil {
			return nil, nil, false
		}
		app, ok := quadletOwner(name, ext, data)
		if !ok {
			continue
		}
		byApp[app] = append(byApp[app], target.Unit{Name: name, Hash: digest(data)})
		if ext == ".container" {
			containerData[name] = data
		}
	}
	return byApp, containerData, true
}

func isQuadletExt(ext string) bool {
	switch ext {
	case ".container", ".volume", ".network", ".pod", ".kube", ".build", ".image", ".artifact":
		return true
	default:
		return false
	}
}

func quadletOwner(name, ext string, data []byte) (string, bool) {
	app := strings.TrimSuffix(strings.TrimPrefix(name, "brine-"), ext)
	if renderedUnitMarker.Match(data) {
		app = strings.TrimSuffix(name, ext)
	} else if !strings.HasPrefix(name, "brine-") {
		return "", false
	}
	return app, appName.MatchString(app)
}

func (c Collector) isRunner(ctx context.Context, home string) bool {
	passwd, e := c.FS.ReadFile(ctx, "/etc/passwd")
	if e != nil {
		return false
	}
	uid := ""
	for _, line := range strings.Split(string(passwd), "\n") {
		f := strings.Split(line, ":")
		if len(f) == 7 && f[0] == c.RunnerUser && f[5] == home {
			uid = f[2]
		}
	}
	status, e := c.FS.ReadFile(ctx, "/proc/self/status")
	if e != nil || uid == "" {
		return false
	}
	for _, line := range strings.Split(string(status), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			f := strings.Fields(line)
			return len(f) == 5 && f[1] == uid && f[2] == uid
		}
	}
	return false
}

func (c Collector) caddy(ctx context.Context, s *target.Snapshot) error {
	const current = "/etc/caddy/brine/current"
	link, e := c.FS.Readlink(ctx, current)
	switch {
	case errors.Is(e, fs.ErrNotExist):
		s.CaddyConfig = absent[target.CaddyConfigSet]()
	case e == nil:
		gen, e := parseGeneration(link)
		if e != nil {
			s.CaddyConfig = target.Observation[target.CaddyConfigSet]{Status: target.Unsupported}
			break
		}
		entries, e := c.FS.ReadDir(ctx, current)
		if e != nil {
			break
		}
		files := []target.CaddyFile{}
		complete := true
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".caddy") {
				continue
			}

			if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}\.caddy$`).MatchString(entry.Name()) {
				complete = false
				break
			}
			data, e := c.FS.ReadFile(ctx, filepath.Join(current, entry.Name()))
			if e != nil {
				complete = false
				break
			}
			files = append(files, target.CaddyFile{Name: entry.Name(), Hash: digest(data)})
		}
		if complete {
			sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
			s.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: gen, Files: files})
		}
	}

	// Check the active endpoint even if adaptation of disk configuration fails.
	live, liveErr := c.probe(ctx, caddyOutputLimit, "curl", "--disable", "--noproxy", "*", "--silent", "--fail", "--max-time", "2", "http://127.0.0.1:2019/config/")
	liveAdmin := unknown[bool]()
	if liveErr == nil {
		liveAdmin = adminBinding([]byte(live))
		if liveAdmin.Value != nil && !*liveAdmin.Value {
			return &ConflictError{}
		}
	}
	// Adapt resolves matchers without guessing hosts from Caddyfile text.
	out, adaptErr := c.probe(ctx, caddyOutputLimit, "caddy", "adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
	if adaptErr != nil {
		return nil
	}
	diskAdmin := adminBinding([]byte(out))
	if diskAdmin.Value != nil && !*diskAdmin.Value {
		return &ConflictError{}
	}
	if liveErr != nil || liveAdmin.Status != target.KnownStatus || diskAdmin.Status != target.KnownStatus {
		return nil
	}
	domains, ok := caddyDomains([]byte(out))
	if !ok {
		return nil
	}
	liveDomains, ok := caddyDomains([]byte(live))
	if !ok || strings.Join(domains, "\x00") != strings.Join(liveDomains, "\x00") || !sameJSON([]byte(out), []byte(live)) {
		return nil
	}
	paths, ok := c.caddySources(ctx, "/etc/caddy/Caddyfile")
	if !ok {
		return nil
	}
	c.caddyProvenance(ctx, s, []byte(out), paths)
	if s.LiveCaddyFiles.Value != nil {
		sort.Slice(*s.LiveCaddyFiles.Value, func(i, j int) bool { return (*s.LiveCaddyFiles.Value)[i].Name < (*s.LiveCaddyFiles.Value)[j].Name })
	}
	return nil

}

func caddyDomains(data []byte) ([]string, bool) {
	var root struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct{ Routes []json.RawMessage }
			}
		}
	}
	if json.Unmarshal(data, &root) != nil {
		return nil, false
	}
	hosts := map[string]bool{}
	valid := true
	var route func(json.RawMessage)
	route = func(raw json.RawMessage) {
		var r struct {
			Match []map[string]json.RawMessage
		}
		if json.Unmarshal(raw, &r) != nil {
			valid = false
			return
		}
		if len(r.Match) == 0 {
			hosts["*"] = true
		}
		for _, m := range r.Match {
			v, ok := m["host"]
			if !ok {
				hosts["*"] = true
				continue
			}
			var names []string
			if json.Unmarshal(v, &names) != nil || len(names) == 0 {
				valid = false
				continue
			}
			for _, name := range names {
				d, e := target.CanonicalDomain(name)
				if e != nil {
					valid = false
				} else {
					hosts[d] = true
				}
			}
		}

	}
	for _, server := range root.Apps.HTTP.Servers {
		for _, raw := range server.Routes {
			route(raw)
		}
	}
	domains := make([]string, 0, len(hosts))
	for d := range hosts {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	return domains, valid
}

// ConflictError refuses an observed Caddy administration listener off loopback.
type ConflictError struct{}

func (*ConflictError) Error() string { return "Caddy administration must be restricted to loopback" }
func (*ConflictError) Code() string  { return "conflict" }

func adminBinding(data []byte) target.Observation[bool] {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return unknown[bool]()
	}
	var config struct {
		Admin struct {
			Listen   string
			Disabled bool
		}
	}
	if json.Unmarshal(data, &config) != nil {
		return unknown[bool]()
	}
	if config.Admin.Disabled {
		return target.Known(true)
	}
	address := config.Admin.Listen
	if address == "" || strings.HasPrefix(address, "unix/") {
		return target.Known(true)
	}
	host, _, e := net.SplitHostPort(address)
	if e != nil {
		return unknown[bool]()
	}
	if host == "localhost" {
		return target.Known(true)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return target.Known(false)
	}
	return target.Known(ip.IsLoopback())
}

func indexSecrets(out string) (map[string][]target.Secret, bool) {
	byOwner := map[string][]target.Secret{}
	names := map[string]bool{}
	ids := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || !safeToken.MatchString(f[0]) || !safeToken.MatchString(f[1]) || ids[f[0]] || names[f[1]] {
			return nil, false
		}
		ids[f[0]] = true
		names[f[1]] = true
		if !strings.HasPrefix(f[1], "brine.") {
			continue
		}
		// Dotted names identify app ownership without guessing.
		if !ops.ValidSecretVersionName(f[1]) {
			return nil, false
		}
		owner := strings.Split(f[1], ".")[1]
		byOwner[owner] = append(byOwner[owner], target.Secret{ID: f[0], Name: f[1]})
	}
	for _, list := range byOwner {
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	}
	return byOwner, true
}

func sameJSON(a, b []byte) bool {
	var left, right any
	return json.Unmarshal(a, &left) == nil && json.Unmarshal(b, &right) == nil && reflect.DeepEqual(left, right)
}

// measureFiles inspects the app's delivered file store with the same bounded
// read publication uses. Entries are observed one by one; only an unreadable
// store directory leaves the whole observation unknown. A missing directory is
// a known empty store.
func measureFiles(ctx context.Context, home, app string) target.Observation[[]target.File] {
	entries, err := appfiles.Store{Home: home}.Inspect(ctx, app)
	if err != nil {
		return unknown[[]target.File]()
	}
	return target.Known(observedFiles(entries))
}

func observedFiles(entries []appfiles.Entry) []target.File {
	files := make([]target.File, 0, len(entries))
	for _, e := range entries {
		files = append(files, target.File{Name: e.Name, Hash: e.Digest, Sealed: e.Sealed, Unreadable: e.Unreadable})
	}
	return files
}
