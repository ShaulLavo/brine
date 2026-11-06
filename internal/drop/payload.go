package drop

import (
	"time"
)

// ActionPayload is a closed action-selected union. Empty payloads belong only
// to keep, expire, delete, publish and TTL disposal. No paths or raw tokens fit.
type ActionPayload struct {
	Create      *CreateInput      `json:"create,omitempty"`
	Share       *ShareInput       `json:"share,omitempty"`
	RevokeShare *RevokeShareInput `json:"revoke_share,omitempty"`
	ReapUpload  *ReapUploadInput  `json:"reap_upload,omitempty"`
	Gateway     *GatewayInput     `json:"gateway,omitempty"`
}

type CreateInput struct {
	UploadID          UploadID `json:"upload_id"`
	PreparationDigest string   `json:"preparation_digest"`
	TokenSHA256       string   `json:"token_sha256"`
	Keep              bool     `json:"keep"`
	SPA               bool     `json:"spa"`
}

type ShareInput struct {
	TokenSHA256 string        `json:"token_sha256"`
	GrantTTL    time.Duration `json:"grant_ttl"`
}

type RevokeShareInput struct {
	GrantID GrantID `json:"grant_id"`
}
type ReapUploadInput struct {
	UploadID UploadID `json:"upload_id"`
}

// GatewayInput binds configuration identity, not configuration review or
// execution authority. U6/U8 must join the genuine installed configuration.
type GatewayInput struct {
	Revision     string `json:"revision"`
	ConfigDigest string `json:"config_digest"`
}

func (p ActionPayload) valid(action Action) bool {
	count := 0
	for _, present := range []bool{p.Create != nil, p.Share != nil, p.RevokeShare != nil, p.ReapUpload != nil, p.Gateway != nil} {
		if present {
			count++
		}
	}
	if count == 0 {
		return action == Keep || action == Expire || action == Delete || action == Publish || action == TTLDispose
	}
	if count != 1 {
		return false
	}
	return p.selectedValid(action)
}

func (p ActionPayload) selectedValid(action Action) bool {
	switch action {
	case Create:
		return p.Create != nil && operationIDPattern.MatchString(string(p.Create.UploadID)) && digestValid(p.Create.PreparationDigest) && digestValid(p.Create.TokenSHA256)
	case Share:
		return p.Share != nil && digestValid(p.Share.TokenSHA256) && p.Share.GrantTTL > 0 && p.Share.GrantTTL <= 7*24*time.Hour
	case RevokeShare:
		return p.RevokeShare != nil && validRandomID(string(p.RevokeShare.GrantID), 'g')
	case ReapUpload:
		return p.ReapUpload != nil && operationIDPattern.MatchString(string(p.ReapUpload.UploadID))
	case GatewayEnable, GatewayDisable:
		return p.Gateway != nil && digestValid(p.Gateway.Revision) && digestValid(p.Gateway.ConfigDigest)
	default:
		return false
	}
}

func (p *ActionPayload) UnmarshalJSON(raw []byte) error {
	type wire ActionPayload
	value, err := decodeRecord[wire](raw, MaxPlanBytes, nil, []string{"create", "share", "revoke_share", "reap_upload", "gateway"})
	if err == nil {
		*p = ActionPayload(value)
	}
	return err
}

func (p *CreateInput) UnmarshalJSON(raw []byte) error {
	type wire CreateInput
	value, err := decodeRecord[wire](raw, MaxPlanBytes, []string{"upload_id", "preparation_digest", "token_sha256", "keep", "spa"}, nil)
	if err == nil {
		*p = CreateInput(value)
	}
	return err
}

func (p *ShareInput) UnmarshalJSON(raw []byte) error {
	type wire ShareInput
	value, err := decodeRecord[wire](raw, MaxPlanBytes, []string{"token_sha256", "grant_ttl"}, nil)
	if err == nil {
		*p = ShareInput(value)
	}
	return err
}

func (p *RevokeShareInput) UnmarshalJSON(raw []byte) error {
	type wire RevokeShareInput
	value, err := decodeRecord[wire](raw, MaxPlanBytes, []string{"grant_id"}, nil)
	if err == nil {
		*p = RevokeShareInput(value)
	}
	return err
}

func (p *ReapUploadInput) UnmarshalJSON(raw []byte) error {
	type wire ReapUploadInput
	value, err := decodeRecord[wire](raw, MaxPlanBytes, []string{"upload_id"}, nil)
	if err == nil {
		*p = ReapUploadInput(value)
	}
	return err
}

func (p *GatewayInput) UnmarshalJSON(raw []byte) error {
	type wire GatewayInput
	value, err := decodeRecord[wire](raw, MaxPlanBytes, []string{"revision", "config_digest"}, nil)
	if err == nil {
		*p = GatewayInput(value)
	}
	return err
}
