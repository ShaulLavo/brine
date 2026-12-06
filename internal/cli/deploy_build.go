package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/ShaulLavo/brine/internal/buildimage"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
	"github.com/ShaulLavo/brine/internal/transport"
)

func (f operationFlags) resolveBuildSpec(ctx context.Context, deps Dependencies, targetInfo transport.Target, specPath string, raw []byte, clientSpec spec.ClientApp, diagnostics io.Writer) ([]byte, spec.App, *deploymentBuild, error) {
	// Probe host version and read target platform before touching git or Podman.
	// sourceCheckedClient checks ping first and refuses mismatched hosts immediately.
	platform, err := f.hostBuildPlatform(ctx, deps)
	if err != nil {
		return nil, spec.App{}, nil, err
	}
	dir, err := f.targetsDir()
	if err != nil {
		return nil, spec.App{}, nil, err
	}
	builder := deps.ImageBuilder
	if builder == nil {
		builder = buildimage.Builder{LookPath: deps.LookPath}
	}
	built, err := builder.Resolve(ctx, buildimage.Request{
		Target:   targetInfo.Name,
		App:      string(clientSpec.App.Name),
		SpecPath: specPath,
		Build:    *clientSpec.Build,
		Platform: platform,
		CacheDir: filepath.Join(dir, "builds"),
	})
	if err != nil {
		return nil, spec.App{}, nil, err
	}
	wireRaw, err := spec.RewriteBuildImage(raw, built.Image)
	if err != nil {
		return nil, spec.App{}, nil, specRefusal(err)
	}
	app, err := parseClientSpec(ctx, specPath, wireRaw, diagnostics)
	if err != nil {
		return nil, spec.App{}, nil, err
	}
	info := &deploymentBuild{
		CommitSHA: built.CommitSHA,
		Platform:  built.Platform,
		Digest:    built.Digest,
		Image:     built.Image,
		Cached:    built.Cached,
	}
	return wireRaw, app, info, nil
}

func (f operationFlags) hostBuildPlatform(ctx context.Context, deps Dependencies) (string, error) {
	response, err := f.call(ctx, deps, "inventory", dispatch.InventoryArgs{})
	if err != nil {
		return "", err
	}
	snapshot, ok := response.Data.(target.Snapshot)
	if !response.OK || !ok {
		return "", result.New(result.TransportInvalidResponse, nil)
	}
	return buildimage.PlatformForArch(snapshot.Arch)
}

func buildDeploymentOutcome(app spec.App, releasePlan *dispatch.Planned, releaseStep deploymentStep) *deploymentOutcome {
	noOp := releaseStep.OperationID == "" || (releasePlan != nil && releasePlan.Kind == plan.NoOp)
	healthStatus := "verified"
	if noOp {
		healthStatus = "unchanged"
	}
	return &deploymentOutcome{
		OperationID:       releaseStep.OperationID,
		Image:             string(app.Image),
		Digest:            imageDigest(string(app.Image)),
		NoOp:              noOp,
		RoutedHTTPSHealth: healthStatus,
		HealthEndpoints:   routedHealthEndpoints(app),
	}
}

func imageDigest(ref string) string {
	_, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return ""
	}
	return digest
}

func routedHealthEndpoints(app spec.App) []string {
	endpoints := make([]string, len(app.Domains))
	for i, domain := range app.Domains {
		endpoints[i] = "https://" + string(domain) + string(app.Health.Path)
	}
	return endpoints
}

func printDeploymentOutcome(w io.Writer, report deploymentReport) error {
	if _, err := fmt.Fprintln(w, "Deployment completed. Each step retains its own operation journal."); err != nil {
		return err
	}
	if report.Build != nil {
		source := "built and pushed"
		if report.Build.Cached {
			source = "cached"
		}
		if _, err := fmt.Fprintf(w, "Build: %s commit %s (%s)\n", report.Build.Platform, report.Build.CommitSHA, source); err != nil {
			return err
		}
	}
	if report.Outcome == nil {
		return nil
	}
	opLine := formatOutcomeOperation(report.Outcome)
	healthLine := formatOutcomeHealth(report.Outcome)
	_, err := fmt.Fprintf(w, "Operation ID: %s\nImage digest: %s\nRouted HTTPS health: %s\n", opLine, report.Outcome.Digest, healthLine)
	return err
}

func formatOutcomeOperation(outcome *deploymentOutcome) string {
	if outcome.OperationID == "" {
		return "none (no-op)"
	}
	if outcome.NoOp {
		return outcome.OperationID + " (no-op)"
	}
	return outcome.OperationID
}

func formatOutcomeHealth(outcome *deploymentOutcome) string {
	status := outcome.RoutedHTTPSHealth
	if status == "verified" {
		status = "verified before commit"
	}
	if len(outcome.HealthEndpoints) == 0 {
		return status
	}
	return status + " (" + strings.Join(outcome.HealthEndpoints, ", ") + ")"
}
