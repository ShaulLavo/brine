package enroll

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/transport"
)

// RegistryLoginRequest stores one registry login in the host's credential
// file. It is an operator admin request, not a permissions action: D8 keeps
// secret values out of the permissions path.
type RegistryLoginRequest struct {
	IdentityKey []byte `json:"identity_key"`
	HostKey     string `json:"host_key"`
	Registry    string `json:"registry"`
	Username    string `json:"username"`
	Password    []byte `json:"password"`
}

// RegistryLoginResponse never carries the password or anything derived from it.
type RegistryLoginResponse struct {
	Registry string `json:"registry"`
	Username string `json:"username"`
	Changed  bool   `json:"changed"`
}

const registryLoginCommand = "brine host registry-login"
const registryLoginHostCommand = `if [ "$(id -u)" -eq 0 ]; then exec /usr/local/bin/brine host registry-login --json; else exec sudo -n /usr/local/bin/brine host registry-login --json; fi`

// RegistryLoginLimit bounds the encoded request on the helper's stdin.
const RegistryLoginLimit = 32 << 10

func (r RegistryLoginRequest) credential() registryauth.Credential {
	return registryauth.Credential{Username: r.Username, Password: string(r.Password)}
}

func validRegistryLogin(r RegistryLoginRequest) bool {
	return registryauth.ValidRegistry(r.Registry) && r.credential().Valid()
}

// DecodeRegistryLoginRequest strictly decodes the helper's stdin.
func DecodeRegistryLoginRequest(raw []byte) (RegistryLoginRequest, error) {
	fields, err := strictjson.Object(raw, "identity_key", "host_key", "registry", "username", "password")
	if err != nil {
		return RegistryLoginRequest{}, err
	}
	var request RegistryLoginRequest
	request.IdentityKey, err = strictjson.Value[[]byte](fields["identity_key"])
	if err != nil || len(request.IdentityKey) != 32 {
		return RegistryLoginRequest{}, strictjson.ErrObject
	}
	request.HostKey, err = strictjson.Value[string](fields["host_key"])
	if err != nil || request.HostKey == "" {
		return RegistryLoginRequest{}, strictjson.ErrObject
	}
	request.Registry, err = strictjson.Value[string](fields["registry"])
	if err != nil {
		return RegistryLoginRequest{}, err
	}
	request.Username, err = strictjson.Value[string](fields["username"])
	if err != nil {
		return RegistryLoginRequest{}, err
	}
	request.Password, err = strictjson.Value[[]byte](fields["password"])
	if err != nil {
		return RegistryLoginRequest{}, err
	}
	if !validRegistryLogin(request) {
		clear(request.Password)
		return RegistryLoginRequest{}, strictjson.ErrObject
	}
	return request, nil
}

// RegistryLoginClient sends one login to the enrolled host over operator
// admin SSH. The password goes on stdin and is never part of argv.
type RegistryLoginClient struct{ Runner localexec.InputRunner }

func (c RegistryLoginClient) Call(ctx context.Context, target transport.Target, configDir, admin string, request RegistryLoginRequest) (RegistryLoginResponse, error) {
	if !validRegistryLogin(request) {
		return RegistryLoginResponse{}, result.New(result.InvalidUsage, nil)
	}
	stdout, runErr, err := adminHelper(c).call(ctx, target, configDir, admin, registryLoginHostCommand, func(identityKey []byte, hostKey string) ([]byte, error) {
		request.IdentityKey = identityKey
		request.HostKey = hostKey
		return json.Marshal(request) // #nosec G117 -- The login travels to the root helper on SSH stdin by design.
	})
	if err != nil {
		return RegistryLoginResponse{}, err
	}
	response, err := decodeRegistryLoginResponse(stdout, request)
	if err != nil {
		return RegistryLoginResponse{}, err
	}
	if runErr != nil {
		// Storing a login is idempotent, so a rerun settles an unknown outcome.
		return RegistryLoginResponse{}, result.New(result.TransportFailure, errors.New("registry login outcome unknown; run it again"))
	}
	return response, nil
}

func decodeRegistryLoginResponse(raw []byte, request RegistryLoginRequest) (RegistryLoginResponse, error) {
	data, err := decodeAdminEnvelope(raw, registryLoginCommand)
	if err != nil {
		return RegistryLoginResponse{}, err
	}
	fields, err := strictjson.Object(data, "registry", "username", "changed")
	if err != nil {
		return RegistryLoginResponse{}, result.New(result.TransportInvalidResponse, nil)
	}
	var response RegistryLoginResponse
	response.Registry, err = strictjson.Value[string](fields["registry"])
	if err == nil {
		response.Username, err = strictjson.Value[string](fields["username"])
	}
	if err == nil {
		response.Changed, err = strictjson.Value[bool](fields["changed"])
	}
	if err != nil || response.Registry != request.Registry || response.Username != request.Username {
		return RegistryLoginResponse{}, result.New(result.TransportInvalidResponse, nil)
	}
	return response, nil
}
