package dispatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/strictjson"
)

type PlanArgs struct {
	Spec            string                `json:"spec"`
	SchemaArtifacts []data.SchemaArtifact `json:"schema_artifacts"`
	Files           []spec.DeliveredFile  `json:"files"`
}

// MarshalJSON encodes files as an array, [] when none: the host refuses null.
func (a PlanArgs) MarshalJSON() ([]byte, error) {
	type wire PlanArgs
	if a.Files == nil {
		a.Files = []spec.DeliveredFile{}
	}
	return json.Marshal(wire(a))
}

type Planned struct {
	PlanID          string                  `json:"plan_id"`
	Kind            plan.Kind               `json:"kind"`
	Diff            *plan.ConfigurationDiff `json:"diff"`
	SchemaArtifacts []data.SchemaArtifact   `json:"schema_artifacts"`
	Conflicts       []plan.Diagnostic       `json:"conflicts"`
}

type Planner interface {
	Plan(context.Context, spec.App) (Planned, error)
}

func decodePlan(raw json.RawMessage) (any, error) {
	f, err := planFields(raw)
	if err != nil {
		return nil, err
	}
	text, err := strictjson.Value[string](f["spec"])
	if err != nil {
		return nil, err
	}
	app, err := spec.Parse([]byte(text))
	if err != nil {
		return nil, err
	}
	artifacts, err := decodeSchemaArtifacts(f["schema_artifacts"])
	if err != nil {
		return nil, err
	}
	if err := app.ResolveSchemas(artifacts); err != nil {
		return nil, err
	}
	files, err := decodeDeliveredFiles(f["files"])
	if err != nil {
		return nil, err
	}
	if err := app.ResolveFiles(files); err != nil {
		return nil, err
	}
	return app, nil
}

// decodeDeliveredFiles accepts exactly a JSON array of {"path", "content"}
// objects whose content is the canonical padded standard base64 string. Null,
// numeric byte arrays, line breaks and other shapes Go's decoder would accept
// are refused.
func decodeDeliveredFiles(raw json.RawMessage) ([]spec.DeliveredFile, error) {
	var items []json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &items) != nil || len(items) > spec.MaxFiles {
		return nil, strictjson.ErrObject
	}
	files := make([]spec.DeliveredFile, 0, len(items))
	for _, item := range items {
		file, err := decodeDeliveredFile(item)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

func decodeDeliveredFile(item json.RawMessage) (spec.DeliveredFile, error) {
	fields, err := strictjson.Object(item, "path", "content")
	if err != nil {
		return spec.DeliveredFile{}, err
	}
	path, err := strictjson.Value[string](fields["path"])
	if err != nil {
		return spec.DeliveredFile{}, err
	}
	encoded, err := strictjson.Value[string](fields["content"])
	if err != nil {
		return spec.DeliveredFile{}, err
	}
	// Decoding skips CR and LF, so require the canonical encoding exactly.
	content, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(content) > spec.MaxFileBytes || base64.StdEncoding.EncodeToString(content) != encoded {
		return spec.DeliveredFile{}, strictjson.ErrObject
	}
	return spec.DeliveredFile{Path: path, Content: content}, nil
}

func decodePlanned(raw json.RawMessage) (Planned, error) {
	keys := []string{"plan_id", "kind", "diff", "conflicts", "schema_artifacts"}
	fields, err := strictjson.Object(raw, keys...)
	if err != nil {
		return Planned{}, err
	}
	p, err := strictjson.Value[Planned](raw)
	if err != nil || !jobs.ValidPlanID(p.PlanID) {
		return Planned{}, strictjson.ErrObject
	}
	if _, err := decodeSchemaArtifacts(fields["schema_artifacts"]); err != nil {
		return Planned{}, err
	}
	switch p.Kind {
	case plan.Create, plan.Update, plan.NoOp, plan.Conflict:
	default:
		return Planned{}, strictjson.ErrObject
	}
	if p.Conflicts == nil || (p.Kind == plan.Conflict) != (len(p.Conflicts) > 0) {
		return Planned{}, strictjson.ErrObject
	}
	return p, nil
}

type PreparationPlanner interface {
	PlanDataPreparation(context.Context, spec.App) (Planned, error)
}
type preparationArgs struct{ App spec.App }

func decodePreparation(raw json.RawMessage) (any, error) {
	value, err := decodePlan(raw)
	if err != nil {
		return nil, err
	}
	return preparationArgs{App: value.(spec.App)}, nil
}

func decodeSchemaArtifacts(raw json.RawMessage) ([]data.SchemaArtifact, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) > 16 {
		return nil, strictjson.ErrObject
	}
	artifacts := make([]data.SchemaArtifact, 0, len(items))
	for _, item := range items {
		fields, err := strictjson.Object(item, "definition", "digest")
		if err != nil {
			return nil, err
		}
		if _, err := strictjson.Object(fields["definition"], "database", "marker", "catalog_sha256"); err != nil {
			return nil, err
		}
		artifact, err := strictjson.Value[data.SchemaArtifact](item)
		if err != nil || !ValidApp(string(artifact.Definition.Database)) || artifact.Definition.Marker == data.EmptyMarker || !jobs.ValidPlanID(artifact.Digest) || !data.ValidMarker(artifact.Definition.Marker) || !data.ValidCatalogHash(artifact.Definition.CatalogSHA256) {
			return nil, strictjson.ErrObject
		}
		artifacts = append(artifacts, artifact)
	}
	return artifacts, nil
}

func NewPlanArgs(raw string, app spec.App) (PlanArgs, error) {
	if len(raw) > RequestLimit/2 {
		return PlanArgs{}, strictjson.ErrObject
	}
	return PlanArgs{Spec: raw, SchemaArtifacts: slices.Clone(app.SchemaArtifacts), Files: app.DeliveredFiles()}, nil
}

func planFields(raw json.RawMessage, extra ...string) (map[string]json.RawMessage, error) {
	if len(raw) > RequestLimit {
		return nil, strictjson.ErrObject
	}
	return strictjson.Object(raw, append([]string{"spec", "schema_artifacts", "files"}, extra...)...)
}
