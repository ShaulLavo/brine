package dispatch

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
)

// PingData is the frozen v1 ping response. Source and Build are optional:
// hosts built before they existed answer with the version only. Source is the
// version plus VCS revision (buildsource.Identity.Source); Build is the
// SHA-256 of the running executable.
type PingData struct {
	ServerVersion    string  `json:"server_version"`
	ProtocolVersions []int   `json:"protocol_versions"`
	Source           *string `json:"source,omitempty"`
	Build            *string `json:"build,omitempty"`
}

// PingIdentity supplies the optional ping fields of the running binary.
type PingIdentity func() (source, build *string)

var buildPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

var errInvalidPing = errors.New("invalid ping response")

// DecodePing reads a ping response from any host version. Known fields keep
// their exact names and types; fields it does not know are ignored, so an
// older or newer host still names its version.
func DecodePing(raw []byte) (PingData, error) {
	var fields map[string]json.RawMessage
	if len(raw) > ResponseLimit || json.Unmarshal(raw, &fields) != nil {
		return PingData{}, errInvalidPing
	}
	var ping PingData
	if json.Unmarshal(fields["server_version"], &ping.ServerVersion) != nil || ping.ServerVersion == "" {
		return PingData{}, errInvalidPing
	}
	if versions, ok := fields["protocol_versions"]; ok && (json.Unmarshal(versions, &ping.ProtocolVersions) != nil || ping.ProtocolVersions == nil || slices.Contains(ping.ProtocolVersions, 0)) {
		return PingData{}, errInvalidPing
	}
	var err error
	if ping.Source, err = optionalString(fields, "source", func(s string) bool { return s != "" }); err != nil {
		return PingData{}, err
	}
	if ping.Build, err = optionalString(fields, "build", buildPattern.MatchString); err != nil {
		return PingData{}, err
	}
	return ping, nil
}

func optionalString(fields map[string]json.RawMessage, name string, valid func(string) bool) (*string, error) {
	raw, ok := fields[name]
	if !ok {
		return nil, nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil || !valid(value) {
		return nil, errInvalidPing
	}
	return &value, nil
}
