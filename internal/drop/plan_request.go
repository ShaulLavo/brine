package drop

import (
	"encoding/json"
	"time"
)

// PlanRequest contains caller input only. Requester, policy, target, resource
// classification and installed gateway revision cannot be asserted here.
type PlanRequest struct {
	Action      Action
	UploadID    UploadID
	Name        Name
	Incarnation IncarnationID
	Keep, SPA   bool
	TokenSHA256 string
	GrantTTL    time.Duration
	GrantID     GrantID
	Gateway     *GatewayInput
}

func requestFields(action Action) ([]string, []string) {
	switch action {
	case Create:
		return []string{"action", "upload_id", "keep", "spa", "token_sha256"}, []string{"name"}
	case Share:
		return []string{"action", "name", "incarnation", "token_sha256", "grant_ttl"}, nil
	case RevokeShare:
		return []string{"action", "name", "incarnation", "grant_id"}, nil
	case ReapUpload:
		return []string{"action", "upload_id"}, nil
	case GatewayEnable, GatewayDisable:
		return []string{"action", "gateway"}, nil
	case Keep, Expire, Delete, Publish, TTLDispose:
		return []string{"action", "name", "incarnation"}, nil
	default:
		return nil, nil
	}
}

func (r PlanRequest) fields() map[string]any {
	fields := map[string]any{"action": r.Action}
	if r.Action.incarnationScoped() && r.Action != Create {
		fields["name"] = r.Name
		fields["incarnation"] = r.Incarnation
	}
	switch r.Action {
	case Create:
		fields["upload_id"] = r.UploadID
		fields["keep"] = r.Keep
		fields["spa"] = r.SPA
		fields["token_sha256"] = r.TokenSHA256
		if r.Name != "" {
			fields["name"] = r.Name
		}
	case Share:
		fields["token_sha256"] = r.TokenSHA256
		fields["grant_ttl"] = r.GrantTTL
	case RevokeShare:
		fields["grant_id"] = r.GrantID
	case ReapUpload:
		fields["upload_id"] = r.UploadID
	case GatewayEnable, GatewayDisable:
		fields["gateway"] = r.Gateway
	}
	return fields
}

func (r PlanRequest) valid() bool {
	if _, err := r.Action.ResourceClass(); err != nil {
		return false
	}
	if r.Action != Create && r.Action.incarnationScoped() && !identityPair(r.Name, r.Incarnation) {
		return false
	}
	if r.Action != Create && (r.Keep || r.SPA) {
		return false
	}
	if r.Action != Create && r.Action != Share && r.TokenSHA256 != "" {
		return false
	}
	if r.Action != Create && r.Action != ReapUpload && r.UploadID != "" {
		return false
	}
	if r.Action != Share && r.GrantTTL != 0 || r.Action != RevokeShare && r.GrantID != "" {
		return false
	}
	if !r.Action.incarnationScoped() && (r.Name != "" || r.Incarnation != "") {
		return false
	}
	if r.Action != GatewayEnable && r.Action != GatewayDisable && r.Gateway != nil {
		return false
	}
	return r.selectedValid()
}

func (r PlanRequest) selectedValid() bool {
	switch r.Action {
	case Create:
		return r.Incarnation == "" && operationIDPattern.MatchString(string(r.UploadID)) && digestValid(r.TokenSHA256) && (r.Name == "" || validName(string(r.Name)) && !Namespace{}.reserved(string(r.Name)))
	case Share:
		return digestValid(r.TokenSHA256) && r.GrantTTL > 0 && r.GrantTTL <= 7*24*time.Hour
	case RevokeShare:
		return validRandomID(string(r.GrantID), 'g')
	case ReapUpload:
		return operationIDPattern.MatchString(string(r.UploadID))
	case GatewayEnable, GatewayDisable:
		return r.Gateway != nil && digestValid(r.Gateway.Revision) && digestValid(r.Gateway.ConfigDigest)
	default:
		return true
	}
}

func (r PlanRequest) MarshalJSON() ([]byte, error) {
	if !r.valid() {
		return nil, ErrRecord
	}
	return json.Marshal(r.fields())
}

func (r *PlanRequest) UnmarshalJSON(raw []byte) error {
	// Read only the discriminant first, then require its exact closed field set.
	var probe struct {
		Action Action `json:"action"`
	}
	if len(raw) > MaxPlanBytes || json.Unmarshal(raw, &probe) != nil {
		return ErrRecord
	}
	required, optional := requestFields(probe.Action)
	if len(required) == 0 || object(raw, required, optional) != nil {
		return ErrRecord
	}
	var wire struct {
		Action      Action        `json:"action"`
		UploadID    UploadID      `json:"upload_id"`
		Name        Name          `json:"name"`
		Incarnation IncarnationID `json:"incarnation"`
		Keep        bool          `json:"keep"`
		SPA         bool          `json:"spa"`
		TokenSHA256 string        `json:"token_sha256"`
		GrantTTL    time.Duration `json:"grant_ttl"`
		GrantID     GrantID       `json:"grant_id"`
		Gateway     *GatewayInput `json:"gateway"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return ErrRecord
	}
	value := PlanRequest(wire)
	if !value.valid() {
		return ErrRecord
	}
	*r = value
	return nil
}
