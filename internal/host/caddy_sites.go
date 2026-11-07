package host

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/ShaulLavo/brine/internal/caddy"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type committedGatewayReader interface {
	ReadCommittedDropGatewayConfig(context.Context) (store.DropGatewayConfig, error)
}

// committedCaddySites reconstructs committed bytes without consulting mutable
// deployment policy. Callers project route presence separately from this map.
func committedCaddySites(ctx context.Context, state plan.BrineState, reader committedGatewayReader) (caddy.State, error) {
	out := caddy.State{Files: map[string]string{}, Sites: map[string]caddy.Site{}}
	for _, release := range state.Releases {
		site, err := committedReleaseSite(release)
		if err != nil {
			return caddy.State{}, err
		}
		name := release.CaddyFile.Name
		if name != release.App+".caddy" || name == caddy.GatewayFile {
			return caddy.State{}, store.ErrInvalid
		}
		if _, exists := out.Sites[name]; exists {
			return caddy.State{}, store.ErrConflict
		}
		out.Files[name], out.Sites[name] = release.CaddyFile.Hash, site
	}
	if reader == nil {
		return caddy.State{}, store.ErrInvalid
	}
	config, err := reader.ReadCommittedDropGatewayConfig(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return caddy.State{}, err
	}
	site, err := caddy.CommittedGatewaySite(config.Head())
	if err != nil {
		return caddy.State{}, err
	}
	out.Files[caddy.GatewayFile], out.Sites[caddy.GatewayFile] = config.FileHash(), site
	return out, nil
}

func committedReleaseSite(release plan.CurrentRelease) (caddy.Site, error) {
	if release.HostPort > 65535 {
		return caddy.Site{}, store.ErrInvalid
	}
	if release.Managed != nil {
		return caddy.CommittedManagedSite(release.Desired, *release.Managed)
	}
	return caddy.CommittedSite(release.Desired, spec.Port(release.HostPort))
}

// selectCommittedCaddySites binds a historical or current file set to exact
// committed routing. Missing files are intentional only at the caller's boundary.
func selectCommittedCaddySites(committed caddy.State, files map[string]string) (map[string]caddy.Site, error) {
	if files[caddy.GatewayFile] != committed.Files[caddy.GatewayFile] {
		return nil, store.ErrConflict
	}
	sites := make(map[string]caddy.Site, len(files))
	for name, hash := range files {
		site, ok := committed.Sites[name]
		if !ok {
			return nil, store.ErrConflict
		}
		raw, err := caddy.Render(site)
		if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != hash {
			return nil, store.ErrConflict
		}
		sites[name] = site
	}
	return sites, nil
}

func observedCommittedCaddyState(ctx context.Context, reader *store.Store, identity target.Identity, observed caddy.State) (caddy.State, error) {
	generation, err := reader.Generation(ctx)
	if err != nil {
		return caddy.State{}, err
	}
	state, err := reader.LoadBrineState(ctx, identity, generation)
	if err != nil {
		return caddy.State{}, err
	}
	committed, err := committedCaddySites(ctx, state, reader)
	if err != nil {
		return caddy.State{}, err
	}
	observed.Sites, err = selectCommittedCaddySites(committed, observed.Files)
	return observed, err
}
