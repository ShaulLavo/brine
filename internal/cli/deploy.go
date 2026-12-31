package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/transport"
	"github.com/spf13/cobra"
)

type deploymentReview struct {
	Release      *dispatch.Planned        `json:"release,omitempty"`
	App          string                   `json:"app"`
	Image        string                   `json:"image"`
	State        dispatch.DeploymentState `json:"state"`
	Preparation  *dispatch.Planned        `json:"preparation,omitempty"`
	Initializers []data.SchemaInitializer `json:"initializers"`
}
type deploymentBuild struct {
	CommitSHA string `json:"commit_sha"`
	Platform  string `json:"platform"`
	Digest    string `json:"digest"`
	Image     string `json:"image"`
	Cached    bool   `json:"cached"`
}
type deploymentOutcome struct {
	OperationID       string   `json:"operation_id,omitempty"`
	Image             string   `json:"image"`
	Digest            string   `json:"digest"`
	NoOp              bool     `json:"no_op,omitempty"`
	RoutedHTTPSHealth string   `json:"routed_https_health"`
	HealthEndpoints   []string `json:"health_endpoints,omitempty"`
}
type deploymentReport struct {
	Build   *deploymentBuild   `json:"build,omitempty"`
	Review  deploymentReview   `json:"review"`
	Steps   []deploymentStep   `json:"steps"`
	Outcome *deploymentOutcome `json:"outcome,omitempty"`
}
type deploymentFailure struct {
	error
	report deploymentReport
	// observed is the step whose operation observation failed, or -1.
	observed int
}

// reportedStep is presentation only; the persisted journal never records it.
type reportedStep struct {
	deploymentStep
	Failed bool `json:"failed,omitempty"`
}

func (e *deploymentFailure) Unwrap() error { return e.error }
func (e *deploymentFailure) machineFailureData() any {
	steps := make([]reportedStep, len(e.report.Steps))
	for i, step := range e.report.Steps {
		steps[i] = reportedStep{deploymentStep: step, Failed: i == e.observed}
	}
	return struct {
		Build  *deploymentBuild `json:"build,omitempty"`
		Review deploymentReview `json:"review"`
		Steps  []reportedStep   `json:"steps"`
	}{e.report.Build, e.report.Review, steps}
}

// fileDigests binds deploy resume to delivered file content, not source names.
func fileDigests(app spec.App) []string {
	digests := make([]string, 0, len(app.Files))
	for _, f := range app.Files {
		digests = append(digests, f.Path+"="+f.SHA256)
	}
	return digests
}

func newDeployCmd(deps Dependencies, modes *machineModes, noInput *bool) *cobra.Command {
	var flags operationFlags
	var yes bool
	var credentialFile string
	cmd := &cobra.Command{Use: "deploy <brine.toml> --target NAME", Short: "Review and run data preparation, initialization and release in order", Long: "Review and run data preparation, initialization and release in order. When brine.toml declares [build] instead of image, deploy probes the host build first, reads the target platform, verifies a clean Git build context, reuses a cached digest or runs local podman build and push, and sends a digest-pinned wire spec without modifying brine.toml on disk.", Args: offlineSpecArg, RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		if !flags.validSelection() {
			return result.New(result.InvalidUsage, nil)
		}
		raw, err := readOfflineInput(args[0], dispatch.RequestLimit/2)
		if err != nil {
			return err
		}
		clientSpec, err := parseClientBuildSpec(cmd.Context(), args[0], raw, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		targetInfo, err := flags.loadTarget(deps)
		if err != nil {
			return err
		}
		closeSession, deps, err := bindTransportSession(deps, flags)
		if err != nil {
			return err
		}
		defer closeSessionInto(closeSession, &retErr)
		wireRaw, app, builtInfo, err := flags.prepareDeploySpec(cmd, deps, *modes, *noInput, yes, targetInfo, args[0], raw, clientSpec)
		if err != nil {
			return err
		}
		request, err := dispatch.NewPlanArgs(string(wireRaw), app)
		if err != nil {
			return result.New(result.InvalidUsage, err)
		}
		identity, err := json.Marshal(struct {
			Target    transport.Target
			Spec      string
			Artifacts []data.SchemaArtifact
			Files     []string
		}{targetInfo, string(wireRaw), app.SchemaArtifacts, fileDigests(app)})
		if err != nil {
			return err
		}
		resume, err := flags.openDeploymentResume(identity)
		if err != nil {
			return err
		}
		defer resume.close()
		observed := -1
		observe := func(i int, err error) error {
			if err != nil {
				observed = i
			}
			return err
		}
		report := deploymentReport{Build: builtInfo, Review: deploymentReview{App: string(app.Name), Image: string(app.Image), Initializers: []data.SchemaInitializer{}}, Steps: resume.journal.Steps}
		defer func() {
			if retErr == nil {
				return
			}
			for _, step := range report.Steps {
				if step.OperationID != "" && !step.Complete {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Inspect unfinished %s with: %s\n", step.Name, flags.command("status", "--operation", step.OperationID))
					break
				}
			}
			retErr = &deploymentFailure{error: retErr, report: report, observed: observed}
		}()
		for i := range resume.journal.Steps {
			step := &resume.journal.Steps[i]
			if step.Complete || step.OperationID != "" || step.PlanID == "" {
				continue
			}
			kind := ops.Deploy
			if step.Name == "credentials" {
				kind = ops.CredentialActivation
			}
			if step.Name == "initialization" {
				kind = ops.DataInitApply
			}
			if kind == ops.Deploy && step.Key == "" {
				continue
			}
			response, err := flags.call(cmd.Context(), deps, "deploy_operation", dispatch.DeploymentOperationQuery{PlanID: step.PlanID, Kind: kind, Key: step.Key})
			if err != nil {
				return err
			}
			recovered, ok := response.Data.(dispatch.DeploymentOperation)
			if !ok || recovered.OperationID != "" && !jobs.ValidID(recovered.OperationID) {
				return result.New(result.TransportInvalidResponse, nil)
			}
			step.OperationID = recovered.OperationID
			if err = resume.save(); err != nil {
				return err
			}
		}
		// Observe accepted work before checkpoint validation, which takes the
		// mutation lock held by a live release. Retained plans still gate fresh work.
		for i := range resume.journal.Steps {
			step := &resume.journal.Steps[i]
			if step.Complete || step.OperationID == "" {
				continue
			}
			retry, err := flags.settledDeploymentFailure(cmd.Context(), deps, *step, string(app.Name))
			if err != nil {
				return observe(i, err)
			}
			if retry {
				continue
			}
			if err = flags.waitDeployment(cmd.Context(), deps, *step); err != nil {
				return observe(i, err)
			}
			step.Complete = true
			if err = resume.save(); err != nil {
				return err
			}
		}
		reviewed, err := flags.reviewDeploymentJournal(cmd.Context(), deps, request, resume.journal.Steps, string(app.Name))
		if err != nil {
			return observe(reviewed.observed, err)
		}
		checkpointPlans := reviewed.plans
		state, err := flags.deploymentState(cmd.Context(), deps, request)
		if err != nil {
			return err
		}
		if reviewed.retired {
			if deploymentFenced(state) {
				return result.New(result.RecoveryRequired, nil)
			}
			// Settled work is not authority under another policy. The empty journal
			// makes this invocation review and approve every step again.
			resume.journal = deploymentJournal{Steps: []deploymentStep{}}
		}
		report.Review.State = state
		if len(state.Databases) != len(app.Databases) {
			return result.New(result.TransportInvalidResponse, nil)
		}
		needsData := false
		missingCredentials := false
		needsPacket := false
		for i, d := range state.Databases {
			if d.Name != string(app.Databases[i].Name) {
				return result.New(result.TransportInvalidResponse, nil)
			}
			needsData = needsData || !d.Initialized
			missingCredentials = missingCredentials || !d.Credentials
			pending := false
			for _, step := range resume.journal.Steps {
				pending = pending || step.Name == "credentials" && step.Database == d.Name && step.OperationID != "" && !step.Complete
			}
			needsPacket = needsPacket || !d.Credentials && !pending
		}
		if needsData && len(app.Initializers) != len(app.Databases) {
			return result.New(result.InvalidUsage, nil)
		}
		var packetBytes []byte
		var packet backupcredentials.Packet
		defer func() { clear(packetBytes); packet.Clear() }()
		if needsData && missingCredentials {
			if credentialFile == "" && needsPacket {
				report.Review.Initializers = app.Initializers
				if !modes.enabled() {
					if err = printDeploymentReview(cmd.Context(), cmd.OutOrStdout(), report.Review, app); err != nil {
						return err
					}
				}
				_, err := fmt.Fprintf(cmd.ErrOrStderr(), "Backup credentials are not delivered. Supply an externally issued 0600 JSON packet; Brine never creates credentials. Run: %s\n", flags.command("deploy", args[0], "--backup-credentials", "credentials.json"))
				if err != nil {
					return err
				}
				return result.New(result.InvalidUsage, nil)
			}
			if credentialFile != "" {
				packetBytes, err = readDeploymentCredentials(credentialFile)
				if err != nil {
					return result.New(result.InvalidUsage, nil)
				}
				packet, err = backupcredentials.DecodePacket(packetBytes)
				if err != nil {
					return result.New(result.InvalidUsage, nil)
				}
			}
		}
		previousComplete := len(resume.journal.Steps) > 0
		for _, step := range resume.journal.Steps {
			previousComplete = previousComplete && step.Complete
		}
		if previousComplete && needsData {
			// A completed workflow is not authority for a later app incarnation
			// or policy. Review the new host facts from scratch.
			resume.journal = deploymentJournal{Steps: []deploymentStep{}}
		}
		if resume.journal.ReviewHash != "" && resume.journal.ReviewHash != state.ReviewHash {
			// This invocation must display and approve the current release diff. The
			// checkpoint is advisory, never approval for a changed decision context.
			last := &resume.journal.Steps[len(resume.journal.Steps)-1]
			if last.OperationID == "" {
				*last = deploymentStep{Name: "release"}
			}
			resume.journal.ReviewHash = state.ReviewHash
		}
		if len(resume.journal.Steps) == 0 {
			resume.journal.Steps = append(resume.journal.Steps, deploymentStep{Name: "preparation"})
			for _, name := range []string{"credentials", "initialization"} {
				for _, database := range app.Databases {
					resume.journal.Steps = append(resume.journal.Steps, deploymentStep{Name: name, Database: string(database.Name)})
				}
			}
			resume.journal.Steps = append(resume.journal.Steps, deploymentStep{Name: "release"})
			resume.journal.ReviewHash = state.ReviewHash
		}
		if len(resume.journal.Steps) != 2+2*len(app.Databases) {
			return result.New(result.InvalidUsage, nil)
		}
		for i := 0; i < len(app.Databases); i++ {
			if resume.journal.Steps[1+i].Name != "credentials" || resume.journal.Steps[1+i].Database != string(app.Databases[i].Name) || resume.journal.Steps[1+len(app.Databases)+i].Name != "initialization" || resume.journal.Steps[1+len(app.Databases)+i].Database != string(app.Databases[i].Name) {
				return result.New(result.InvalidUsage, nil)
			}
		}
		report.Steps = resume.journal.Steps
		report.Review.Preparation = checkpointPlans["preparation"]
		report.Review.Release = checkpointPlans["release"]
		if !needsData {
			for i := 0; i < len(report.Steps)-1; i++ {
				if report.Steps[i].OperationID == "" {
					report.Steps[i].Complete = true
				}
			}
		}
		if needsData {
			report.Review.Initializers = app.Initializers
			if resume.journal.Steps[0].PlanID == "" || deploymentNeedsPreparation(state) {
				// Retain the original preparation identities across lost responses.
				step := &resume.journal.Steps[0]
				if step.PlanID == "" {
					p, err := flags.deploymentPlan(cmd.Context(), deps, "data_prepare_plan", request)
					if err != nil {
						return err
					}
					if p.Kind == plan.Conflict {
						return result.New(result.Conflict, nil)
					}
					step.PlanID = p.PlanID
					report.Review.Preparation = &p
					if err = resume.save(); err != nil {
						return err
					}
				} else {
					report.Review.Preparation = checkpointPlans["preparation"]
				}
			}
		} else {
			p, err := flags.deploymentPlan(cmd.Context(), deps, "plan", request)
			report.Review.Release = &p
			if err != nil {
				return err
			}
			if p.Kind == plan.Conflict {
				return result.New(result.Conflict, nil)
			}
			if report.Steps[len(report.Steps)-1].Complete && p.Kind != plan.NoOp {
				report.Steps[len(report.Steps)-1] = deploymentStep{Name: "release", PlanID: p.PlanID}
			}
			if report.Steps[len(report.Steps)-1].OperationID == "" && !report.Steps[len(report.Steps)-1].Complete {
				report.Steps[len(report.Steps)-1].PlanID = p.PlanID
			}
			if p.Kind == plan.NoOp && report.Steps[len(report.Steps)-1].OperationID == "" {
				report.Steps[len(report.Steps)-1].Complete = true
			}
		}
		if !modes.enabled() {
			if err = printDeploymentReview(cmd.Context(), cmd.OutOrStdout(), report.Review, app); err != nil {
				return err
			}
		}
		if !yes {
			if modes.enabled() || *noInput {
				if modes.enabled() {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), report))
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "No changes applied. Rerun with --yes after reviewing.")
				return err
			}
			if err = RequestInput(cmd, func(ctx context.Context, input io.Reader, output io.Writer) error {
				if _, err := fmt.Fprintln(output, "Type yes to approve these steps:"); err != nil {
					return err
				}
				return readDeploymentApproval(ctx, input)
			}); err != nil {
				return err
			}
		}
		if err = resume.save(); err != nil {
			return err
		}
		runData := needsData
		for _, previous := range resume.journal.Steps[:len(resume.journal.Steps)-1] {
			runData = runData || previous.OperationID != "" && !previous.Complete
		}
		if runData {
			// Observe unfinished detached work before asking live facts to permit a new
			// attempt. Recovery-required work is inspected, never blindly replayed.
			for i := 0; i < len(resume.journal.Steps)-1; i++ {
				step := &resume.journal.Steps[i]
				if step.Complete {
					continue
				}
				if step.OperationID != "" {
					retry, err := flags.settledDeploymentFailure(cmd.Context(), deps, *step, string(app.Name))
					if err != nil {
						return observe(i, err)
					}
					if !retry {
						if err = flags.waitDeployment(cmd.Context(), deps, *step); err != nil {
							return observe(i, err)
						}
						step.Complete = true
						if err = resume.save(); err != nil {
							return err
						}
						continue
					}
					fresh, err := flags.deploymentState(cmd.Context(), deps, request)
					if err != nil {
						return err
					}
					if fresh.ReviewHash != report.Review.State.ReviewHash || deploymentFenced(fresh) {
						return result.New(result.RecoveryRequired, nil)
					}
					*step = deploymentStep{Name: step.Name, Database: step.Database}
					if err = resume.save(); err != nil {
						return err
					}
				}
				fresh, err := flags.deploymentState(cmd.Context(), deps, request)
				if err != nil {
					return err
				}
				if fresh.ReviewHash != report.Review.State.ReviewHash {
					return flags.changedDeploymentReview(cmd, deps, request, &report, app, nil)
				}
				var db dispatch.DeploymentDatabase
				for _, candidate := range fresh.Databases {
					if candidate.Name == step.Database {
						db = candidate
					}
				}
				if deploymentFenced(fresh) {
					return result.New(result.RecoveryRequired, nil)
				}
				completed := step.Name == "preparation" && !deploymentNeedsPreparation(fresh) || step.Name == "credentials" && db.Credentials || step.Name == "initialization" && db.Initialized
				if completed {
					step.Complete = true
					if err = resume.save(); err != nil {
						return err
					}
					continue
				}
				var op string
				var payload any
				switch step.Name {
				case "preparation":
					if step.PlanID == "" {
						p, err := flags.deploymentPlan(cmd.Context(), deps, "data_prepare_plan", request)
						if err != nil {
							return err
						}
						if p.Kind == plan.Conflict {
							return result.New(result.Conflict, nil)
						}
						step.PlanID = p.PlanID
					}
					op = "apply"
					if step.Key == "" {
						step.Key, err = randomOperationKey()
						if err != nil {
							return err
						}
					}
					payload = dispatch.ApplyArgs{PlanID: step.PlanID, IdempotencyKey: step.Key}
				case "credentials":
					if len(packetBytes) == 0 {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Backup credentials are required for a fresh attempt. Run: %s\n", flags.command("deploy", args[0], "--backup-credentials", "credentials.json"))
						return result.New(result.InvalidUsage, nil)
					}
					if step.PlanID == "" {
						response, err := flags.call(cmd.Context(), deps, "backup_credentials_plan", dispatch.BackupCredentialPlanArgs{App: string(app.Name), Database: db.Name, ExpiresAt: packet.Expiry()})
						if err != nil {
							return err
						}
						p, ok := response.Data.(backupcredentials.Plan)
						if !ok || !p.Valid() || p.Scope.App != string(app.Name) {
							return result.New(result.TransportInvalidResponse, nil)
						}
						step.PlanID = p.ID
					}
					op = "backup_credentials_set"
					payload, err = dispatch.EncodeBackupCredentialSet(string(app.Name), db.Name, step.PlanID, packetBytes)
					if err != nil {
						return err
					}
				case "initialization":
					if step.PlanID == "" {
						var initializer data.SchemaInitializer
						for _, candidate := range app.Initializers {
							if string(candidate.Definition.Database) == step.Database {
								initializer = candidate
							}
						}
						artifact, bytes, err := initializer.Artifact()
						if err != nil {
							return err
						}
						response, err := flags.call(cmd.Context(), deps, "data_init_plan", dispatch.DataInitPlanArgs{App: string(app.Name), FirstReleasePlan: resume.journal.Steps[0].PlanID, Artifact: artifact.Digest, ArtifactBytes: bytes})
						if err != nil {
							return err
						}
						p, ok := response.Data.(datainit.Plan)
						if !ok || !p.Valid() || p.Definition != artifact.Definition || p.Request.Artifact != artifact.Digest {
							return result.New(result.TransportInvalidResponse, nil)
						}
						step.PlanID = p.ID
					}
					op = "data_init_apply"
					payload = dispatch.DataInitApplyArgs{App: string(app.Name), PlanID: step.PlanID}
				}
				checked, err := flags.deploymentCheckpoint(cmd.Context(), deps, request, *step)
				if err != nil {
					return err
				}
				if checked.ReviewHash != report.Review.State.ReviewHash {
					return flags.changedDeploymentReview(cmd, deps, request, &report, app, nil)
				}
				if err = resume.save(); err != nil {
					return err
				}
				response, err := flags.call(cmd.Context(), deps, op, payload)
				if wire, ok := payload.(json.RawMessage); ok {
					clear(wire)
				}
				if err != nil {
					return err
				}
				accepted, ok := response.Data.(jobs.Accepted)
				if !ok || !response.OK || accepted.Status != "accepted" || !jobs.ValidID(accepted.OperationID) {
					return result.New(result.TransportInvalidResponse, nil)
				}
				step.OperationID = accepted.OperationID
				if err = resume.save(); err != nil {
					return err
				}
				if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "%s operation_id=%s\n", step.Name, step.OperationID); err != nil {
					return err
				}
				if err = flags.waitDeployment(cmd.Context(), deps, *step); err != nil {
					return observe(i, err)
				}
				step.Complete = true
				if err = resume.save(); err != nil {
					return err
				}
			}
		}
		last := len(resume.journal.Steps) - 1
		step := &resume.journal.Steps[last]
		if step.OperationID != "" && !step.Complete {
			retry, err := flags.settledDeploymentFailure(cmd.Context(), deps, *step, string(app.Name))
			if err != nil {
				return observe(last, err)
			}
			if retry {
				*step = deploymentStep{Name: "release"}
				if err = resume.save(); err != nil {
					return err
				}
			}
		}
		if !step.Complete {
			if step.OperationID == "" {
				fresh, err := flags.deploymentState(cmd.Context(), deps, request)
				if err != nil {
					return err
				}
				if fresh.ReviewHash != report.Review.State.ReviewHash {
					if err = flags.changedDeploymentReview(cmd, deps, request, &report, app, step); err != nil {
						return err
					}
				}
				if step.PlanID == "" {
					p, err := flags.deploymentPlan(cmd.Context(), deps, "plan", request)
					if err != nil {
						return err
					}
					if p.Kind == plan.Conflict {
						return result.New(result.Conflict, nil)
					}
					step.PlanID = p.PlanID
					if p.Kind == plan.NoOp {
						step.Complete = true
					}
				}
				if !step.Complete {
					checked, err := flags.deploymentCheckpoint(cmd.Context(), deps, request, *step)
					if err != nil {
						return err
					}
					if checked.ReviewHash != report.Review.State.ReviewHash || report.Review.Release != nil && checked.PlanID != report.Review.Release.PlanID {
						if err = flags.changedDeploymentReview(cmd, deps, request, &report, app, step); err != nil {
							return err
						}
					}
					if step.Key == "" {
						step.Key, err = randomOperationKey()
						if err != nil {
							return err
						}
					}
					if err = resume.save(); err != nil {
						return err
					}
					response, err := flags.call(cmd.Context(), deps, "apply", dispatch.ApplyArgs{PlanID: step.PlanID, IdempotencyKey: step.Key})
					if err != nil {
						return err
					}
					accepted, ok := response.Data.(jobs.Accepted)
					if !ok || !response.OK || !jobs.ValidID(accepted.OperationID) {
						return result.New(result.TransportInvalidResponse, nil)
					}
					step.OperationID = accepted.OperationID
					if err = resume.save(); err != nil {
						return err
					}
				}
			}
			if !step.Complete {
				if err = flags.waitDeployment(cmd.Context(), deps, *step); err != nil {
					return observe(last, err)
				}
				step.Complete = true
			}
			if err = resume.save(); err != nil {
				return err
			}
		}
		report.Outcome = buildDeploymentOutcome(app, report.Review.Release, resume.journal.Steps[last])
		if modes.enabled() {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), report))
		}
		return printDeploymentOutcome(cmd.OutOrStdout(), report)
	}}
	flags.register(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "Approve the combined review and execute in order")
	cmd.Flags().StringVar(&credentialFile, "backup-credentials", "", "Existing 0600 JSON packet with externally issued backup credentials")
	return cmd
}

func (f operationFlags) deploymentState(ctx context.Context, deps Dependencies, request dispatch.PlanArgs) (dispatch.DeploymentState, error) {
	response, err := f.call(ctx, deps, "deploy_state", request)
	if err != nil {
		return dispatch.DeploymentState{}, err
	}
	state, ok := response.Data.(dispatch.DeploymentState)
	if !response.OK || !ok || !jobs.ValidPlanID(state.ReviewHash) {
		return dispatch.DeploymentState{}, result.New(result.TransportInvalidResponse, nil)
	}
	return state, nil
}
func (f operationFlags) deploymentPlan(ctx context.Context, deps Dependencies, op string, request dispatch.PlanArgs) (dispatch.Planned, error) {
	response, err := f.call(ctx, deps, op, request)
	if err != nil {
		return dispatch.Planned{}, err
	}
	p, ok := response.Data.(dispatch.Planned)
	if !response.OK || !ok || !jobs.ValidPlanID(p.PlanID) {
		return dispatch.Planned{}, result.New(result.TransportInvalidResponse, nil)
	}
	return p, nil
}
func (f operationFlags) waitDeployment(ctx context.Context, deps Dependencies, step deploymentStep) error {
	kind := ops.Deploy
	if step.Name == "credentials" {
		kind = ops.CredentialActivation
	}
	if step.Name == "initialization" {
		kind = ops.DataInitApply
	}
	if kind.IsTask() {
		value, err := f.waitTask(ctx, deps, jobs.Accepted{Status: "accepted", OperationID: step.OperationID}, kind, false)
		if err != nil {
			return err
		}
		switch r := value.(type) {
		case datainit.Operation:
			if r.PlanID != step.PlanID {
				return result.New(result.TransportInvalidResponse, nil)
			}
		case backupcredentials.Receipt:
			if r.PlanID != step.PlanID {
				return result.New(result.TransportInvalidResponse, nil)
			}
		default:
			return result.New(result.TransportInvalidResponse, nil)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, systemd.JobRuntimeLimit+time.Minute)
	defer cancel()
	for {
		response, err := f.call(ctx, deps, "operation", dispatch.OperationArgs{OperationID: step.OperationID})
		if err != nil {
			return err
		}
		s, ok := response.Data.(jobs.Status)
		if !response.OK || !ok || s.Operation.ID != step.OperationID || s.Operation.Kind != kind {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if s.Operation.PlanID != step.PlanID {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if s.Operation.State == ops.Succeeded {
			return nil
		}
		if s.Operation.State == ops.RecoveryRequired {
			return result.New(result.RecoveryRequired, nil)
		}
		if s.Operation.State.IsTerminal() {
			return result.New(result.DeployStepFailed, nil)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result.New(result.Interrupted, ctx.Err())
		case <-timer.C:
		}
	}
}
func readDeploymentCredentials(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > backupcredentials.PacketLimit {
		return nil, backupcredentials.ErrInvalid
	}
	file, err := os.Open(path) // #nosec G304 -- Explicit client credential file, admitted by regular-file, identity and 0600 checks.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm() != 0600 {
		return nil, backupcredentials.ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, backupcredentials.PacketLimit+1))
	if err != nil || len(raw) > backupcredentials.PacketLimit {
		clear(raw)
		return nil, backupcredentials.ErrInvalid
	}
	return raw, nil
}
func printDeploymentReview(ctx context.Context, w io.Writer, review deploymentReview, app spec.App) error {
	if _, err := fmt.Fprintf(w, "Combined deployment review for %s\n1. Data preparation (no writer or replica starts):\n", review.App); err != nil {
		return err
	}
	for i, d := range review.State.Databases {
		declaration := app.Databases[i]
		state := "allocate and verify"
		if d.Prepared {
			state = "already prepared"
		}
		if _, err := fmt.Fprintf(w, "  %s: %s; root %s; container %s/%s; backup destination %s\n", d.Name, state, declaration.PersistentRoot, declaration.MountPath, declaration.Filename, declaration.BackupDestination); err != nil {
			return err
		}
	}
	if review.Preparation != nil {
		if _, err := fmt.Fprintf(w, "  Preparation plan: %s\n", review.Preparation.PlanID); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w, "2. Backup credentials (externally issued, never minted):"); err != nil {
		return err
	}
	for _, d := range review.State.Databases {
		state := "delivery required from the 0600 packet"
		if d.Credentials {
			state = "already delivered"
		}
		if _, err := fmt.Fprintf(w, "  %s: %s\n", d.Name, state); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w, "3. Schema initialization after an independently verified empty restore point:"); err != nil {
		return err
	}
	for _, initializer := range review.Initializers {
		if _, err := fmt.Fprintf(w, "Database %s, marker %s, catalog %s\n", initializer.Definition.Database, initializer.Definition.Marker, initializer.Definition.CatalogSHA256); err != nil {
			return err
		}
		for _, statement := range initializer.Statements {
			if _, err := fmt.Fprintf(w, "%s;\n", statement); err != nil {
				return err
			}
		}
		catalog, err := data.InitializerCatalog(ctx, initializer)
		if err != nil {
			return err
		}
		raw, err := json.MarshalIndent(catalog, "", "  ")
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "Resulting catalog:\n%s\n", raw); err != nil {
			return err
		}
	}
	if review.Release != nil {
		if _, err := fmt.Fprintf(w, "Release plan: %s (%s)\n", review.Release.PlanID, review.Release.Kind); err != nil {
			return err
		}
		if review.Release.Diff != nil {
			if err := json.NewEncoder(w).Encode(review.Release.Diff); err != nil {
				return err
			}
		}
	}
	_, err := fmt.Fprintf(w, "4. Release: %s, port %d, domains %v\nReview hash: %s\nDependent immutable plans are built after their prerequisites; policy or desired changes stop execution.\n", review.Image, app.ContainerPort, app.Domains, review.State.ReviewHash)
	return err
}

// resolutionSettled mirrors the host review gate: a resolve that committed or
// restored the previous state settles its whole family.
func resolutionSettled(s ops.State) bool { return s == ops.Succeeded || s == ops.RolledBack }

// Only explicitly settled failures, or a recovery settled by its resolve family,
// can admit a fresh attempt on a rerun. Live affirmative facts and the existing
// engines still own mutation admission.
func (f operationFlags) settledDeploymentFailure(ctx context.Context, deps Dependencies, step deploymentStep, app string) (bool, error) {
	response, err := f.call(ctx, deps, "operation", dispatch.OperationArgs{OperationID: step.OperationID})
	if err != nil {
		return false, err
	}
	s, ok := response.Data.(jobs.Status)
	if !response.OK || !ok || s.Operation.App != app || s.Operation.ID != step.OperationID {
		return false, result.New(result.TransportInvalidResponse, nil)
	}
	kind := ops.Deploy
	if step.Name == "credentials" {
		kind = ops.CredentialActivation
	}
	if step.Name == "initialization" {
		kind = ops.DataInitApply
	}
	if s.Operation.Kind != kind || kind.IsTask() && s.Operation.SecretRef != step.PlanID || !kind.IsTask() && s.Operation.PlanID != step.PlanID {
		return false, result.New(result.TransportInvalidResponse, nil)
	}
	if s.Operation.State == ops.RecoveryRequired {
		// A settled resolve in the family settled the journaled operation, as the
		// host review gate counts it. Live facts decide whether a release
		// committed or a fresh attempt is needed.
		if s.ResolvedBy != nil && resolutionSettled(s.ResolvedBy.State) {
			return true, nil
		}
		return false, result.New(result.RecoveryRequired, nil)
	}
	return s.Operation.State == ops.Failed || s.Operation.State == ops.RolledBack, nil
}

func deploymentNeedsPreparation(s dispatch.DeploymentState) bool {
	for _, d := range s.Databases {
		if !d.Prepared {
			return true
		}
	}
	return false
}
func deploymentFenced(s dispatch.DeploymentState) bool {
	for _, d := range s.Databases {
		if d.Fenced {
			return true
		}
	}
	return false
}

// deploymentCheckpoint admits a retained step for a new effect, so a step
// reviewed under another policy refuses.
func (f operationFlags) deploymentCheckpoint(ctx context.Context, deps Dependencies, request dispatch.PlanArgs, step deploymentStep) (dispatch.DeploymentCheckpoint, error) {
	checked, err := f.readDeploymentCheckpoint(ctx, deps, request, step)
	if err != nil {
		return dispatch.DeploymentCheckpoint{}, err
	}
	if checked.PolicyChanged {
		return dispatch.DeploymentCheckpoint{}, result.New(result.Conflict, nil)
	}
	return checked, nil
}

func (f operationFlags) readDeploymentCheckpoint(ctx context.Context, deps Dependencies, request dispatch.PlanArgs, step deploymentStep) (dispatch.DeploymentCheckpoint, error) {
	response, err := f.call(ctx, deps, "deploy_checkpoint", dispatch.DeploymentCheckpointArgs{Spec: request.Spec, SchemaArtifacts: request.SchemaArtifacts, Files: request.Files, PlanID: step.PlanID, Step: step.Name, Database: step.Database})
	if err != nil {
		return dispatch.DeploymentCheckpoint{}, err
	}
	checked, ok := response.Data.(dispatch.DeploymentCheckpoint)
	ordinary := step.Name == "preparation" || step.Name == "release"
	if !ok || !response.OK || checked.PlanID != step.PlanID || !jobs.ValidPlanID(checked.ReviewHash) || (checked.Planned != nil) != ordinary || checked.Planned != nil && checked.Planned.PlanID != step.PlanID {
		return dispatch.DeploymentCheckpoint{}, result.New(result.TransportInvalidResponse, nil)
	}
	return checked, nil
}
func (f operationFlags) changedDeploymentReview(cmd *cobra.Command, deps Dependencies, request dispatch.PlanArgs, report *deploymentReport, app spec.App, release *deploymentStep) error {
	p, err := f.deploymentPlan(cmd.Context(), deps, "plan", request)
	if err != nil {
		return err
	}
	report.Review.Release = &p
	jsonMode, _ := cmd.Flags().GetBool("json")
	jsonlMode, _ := cmd.Flags().GetBool("jsonl")
	if !jsonMode && !jsonlMode {
		if err = printDeploymentReview(cmd.Context(), cmd.OutOrStdout(), report.Review, app); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(cmd.ErrOrStderr(), "Deployment decision facts changed after approval. No new step was submitted. The new release diff requires fresh approval."); err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	if yes || jsonMode || jsonlMode || release == nil {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Rerun to review and approve the changed deployment.")
		return result.New(result.Conflict, nil)
	}
	fresh, err := f.deploymentState(cmd.Context(), deps, request)
	if err != nil {
		return err
	}
	candidate := deploymentStep{Name: "release", PlanID: p.PlanID}
	checked, err := f.deploymentCheckpoint(cmd.Context(), deps, request, candidate)
	if err != nil {
		return err
	}
	if checked.ReviewHash != fresh.ReviewHash || p.Kind == plan.Conflict {
		return result.New(result.Conflict, nil)
	}
	if err = RequestInput(cmd, func(ctx context.Context, input io.Reader, output io.Writer) error {
		if _, err := fmt.Fprintln(output, "Type yes to approve the changed release diff:"); err != nil {
			return err
		}
		return readDeploymentApproval(ctx, input)
	}); err != nil {
		return err
	}
	report.Review.State = fresh
	*release = candidate
	return nil
}
