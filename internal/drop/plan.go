package drop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"time"
)

const MaxPlanBytes = 64 << 10
const PlanTTL = 15 * time.Minute

type Action string

const (
	Create         Action = "create"
	Share          Action = "share"
	RevokeShare    Action = "revoke_share"
	Keep           Action = "keep"
	Expire         Action = "expire"
	Delete         Action = "delete"
	Publish        Action = "publish"
	ReapUpload     Action = "reap_upload"
	TTLDispose     Action = "ttl_dispose"
	GatewayEnable  Action = "gateway_enable"
	GatewayDisable Action = "gateway_disable"
)

type ResourceClass string

const (
	DropLocal     ResourceClass = "drop-local"
	GlobalGateway ResourceClass = "global-gateway"
)

type Origin string

const (
	CLI     Origin = "cli"
	Browser Origin = "browser"
	TTL     Origin = "ttl"
	Sweeper Origin = "sweeper"
)

func (a Action) ResourceClass() (ResourceClass, error) {
	switch a {
	case GatewayEnable, GatewayDisable:
		return GlobalGateway, nil
	case Create, Share, RevokeShare, Keep, Expire, Delete, Publish, ReapUpload, TTLDispose:
		return DropLocal, nil
	default:
		return "", ErrRecord
	}
}

func (a Action) incarnationScoped() bool {
	return a != GatewayEnable && a != GatewayDisable && a != ReapUpload
}

// Plan is inert canonical input. Requester is injected by trusted composition,
// omitted from JSON, and included in the fingerprint. TargetHash binds the target
// identity, not a network destination or authority to access one.
type Plan struct {
	ID              string        `json:"id"`
	Action          Action        `json:"action"`
	Incarnation     IncarnationID `json:"incarnation,omitempty"`
	Name            Name          `json:"name,omitempty"`
	TreeDigest      string        `json:"tree_digest,omitempty"`
	Payload         ActionPayload `json:"payload"`
	GatewayRevision string        `json:"gateway_revision"`
	ResourceClass   ResourceClass `json:"resource_class"`
	StateVersion    uint64        `json:"state_version"`
	PolicyHash      string        `json:"policy_hash"`
	Origin          Origin        `json:"origin"`
	Requester       string        `json:"-"`
	TargetHash      string        `json:"target_hash"`
	CreatedAt       time.Time     `json:"created_at"`
	ExpiresAt       time.Time     `json:"expires_at"`
}

var requesterPattern = regexp.MustCompile(`^deploy:[0-9a-f]{64}$`)

type planWire Plan

func NewPlan(p Plan) (Plan, error) {
	p.ID = ""
	p.CreatedAt = p.CreatedAt.UTC()
	p.ExpiresAt = p.ExpiresAt.UTC()
	if !p.validFields() {
		return Plan{}, ErrRecord
	}
	id, err := p.fingerprint()
	if err != nil {
		return Plan{}, err
	}
	p.ID = id
	return p, nil
}

func (p Plan) validFields() bool {
	resource, err := p.Action.ResourceClass()
	if err != nil || p.ResourceClass != resource || !p.Payload.valid(p.Action) {
		return false
	}
	if !requesterPattern.MatchString(p.Requester) || !digestValid(p.TargetHash) {
		return false
	}
	if !digestValid(p.PolicyHash) || !digestValid(p.GatewayRevision) {
		return false
	}
	if p.CreatedAt.IsZero() || !p.ExpiresAt.Equal(p.CreatedAt.Add(PlanTTL)) {
		return false
	}
	if p.Origin != CLI && p.Origin != Browser && p.Origin != TTL && p.Origin != Sweeper {
		return false
	}
	if p.Origin == Browser && (resource == GlobalGateway || p.Action == ReapUpload || p.Action == TTLDispose) {
		return false
	}
	if p.Action.incarnationScoped() && (!identityPair(p.Name, p.Incarnation) || p.StateVersion == 0) {
		return false
	}
	if !p.Action.incarnationScoped() && (p.Name != "" || p.Incarnation != "" || p.StateVersion != 0) {
		return false
	}
	if p.Action == Create {
		return digestValid(p.TreeDigest)
	}
	return p.TreeDigest == ""
}

func (p Plan) fingerprint() (string, error) {
	p.ID = ""
	raw, err := json.Marshal(struct {
		Plan      planWire `json:"plan"`
		Requester string   `json:"requester"`
	}{planWire(p), p.Requester})
	if err != nil || len(raw) > MaxPlanBytes {
		return "", ErrRecord
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func (p Plan) MarshalJSON() ([]byte, error) {
	id, err := p.fingerprint()
	if err != nil || !p.validFields() || p.ID != id {
		return nil, ErrRecord
	}
	raw, err := json.Marshal(planWire(p))
	if err != nil || len(raw) > MaxPlanBytes {
		return nil, ErrRecord
	}
	return raw, nil
}

// DecodePlan needs the protected requester separately. JSON cannot assert it.
func DecodePlan(raw []byte, requester string) (Plan, error) {
	value, err := decodeRecord[planWire](raw, MaxPlanBytes, []string{"id", "action", "payload", "gateway_revision", "resource_class", "state_version", "policy_hash", "origin", "target_hash", "created_at", "expires_at"}, []string{"incarnation", "name", "tree_digest"})
	if err != nil {
		return Plan{}, err
	}
	p := Plan(value)
	p.CreatedAt = p.CreatedAt.UTC()
	p.ExpiresAt = p.ExpiresAt.UTC()
	p.Requester = requester
	id, err := p.fingerprint()
	if err != nil || !p.validFields() || p.ID != id {
		return Plan{}, ErrRecord
	}
	return p, nil
}

// UnmarshalJSON cannot recover a trusted requester. Use DecodePlan explicitly.
func (*Plan) UnmarshalJSON([]byte) error { return ErrRecord }
