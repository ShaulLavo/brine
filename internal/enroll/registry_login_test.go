package enroll

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

const loginPassword = "ghp_fixtureRegistryToken0123456789" // #nosec G101 -- Fake token the tests check stays out of argv and errors.

func loginRequest() RegistryLoginRequest {
	return RegistryLoginRequest{Registry: "ghcr.io", Username: "robot", Password: []byte(loginPassword)}
}

func TestRegistryLoginSendsThePasswordOnlyOnStdin(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	raw, err := json.Marshal(result.Success(registryLoginCommand, RegistryLoginResponse{Registry: "ghcr.io", Username: "robot", Changed: true}))
	if err != nil {
		t.Fatal(err)
	}
	ssh := &permissionsSSH{response: raw}
	response, err := (RegistryLoginClient{Runner: ssh}).Call(t.Context(), target, dir, "operator@fixture", loginRequest())
	if err != nil || !response.Changed {
		t.Fatal(response, err)
	}
	if ssh.calls != 1 || ssh.command.Path != "ssh" || ssh.command.Args[len(ssh.command.Args)-1] != registryLoginHostCommand {
		t.Fatal("not one fixed admin request")
	}
	for _, option := range []string{"StrictHostKeyChecking=yes", "HostKeyAlias=brine-pin", "BatchMode=yes", "ForwardAgent=no"} {
		if !slices.Contains(ssh.command.Args, option) {
			t.Fatal("missing option", option)
		}
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(loginPassword))
	for _, arg := range append(ssh.command.Args, ssh.command.Env...) {
		if strings.Contains(arg, loginPassword) || strings.Contains(arg, encoded) {
			t.Fatal("password in argv or environment")
		}
	}
	request, err := DecodeRegistryLoginRequest(ssh.command.Stdin)
	if err != nil || string(request.Password) != loginPassword || request.HostKey != target.PinnedHostKey || len(request.IdentityKey) != 32 {
		t.Fatal("stdin does not carry the bound login", err)
	}
}

func TestRegistryLoginRefusesMismatchedOrUnknownOutcome(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	other, _ := json.Marshal(result.Success(registryLoginCommand, RegistryLoginResponse{Registry: "docker.io", Username: "robot"}))
	wrongCommand, _ := json.Marshal(result.Success("brine host permissions", RegistryLoginResponse{Registry: "ghcr.io", Username: "robot"}))
	refused, _ := json.Marshal(result.Failure(registryLoginCommand, result.New(result.PolicyRefused, nil)))
	ok, _ := json.Marshal(result.Success(registryLoginCommand, RegistryLoginResponse{Registry: "ghcr.io", Username: "robot"}))
	for name, tc := range map[string]struct {
		stdout []byte
		runErr error
		code   result.Code
	}{
		"other registry":  {other, nil, result.TransportInvalidResponse},
		"other command":   {wrongCommand, nil, result.TransportInvalidResponse},
		"empty":           {nil, errors.New("exit 255"), result.TransportInvalidResponse},
		"helper refusal":  {refused, errors.New("exit 4"), result.PolicyRefused},
		"unknown outcome": {ok, errors.New("exit 255"), result.TransportFailure},
	} {
		t.Run(name, func(t *testing.T) {
			ssh := &permissionsSSH{response: tc.stdout, err: tc.runErr}
			_, err := (RegistryLoginClient{Runner: ssh}).Call(t.Context(), target, dir, "operator@fixture", loginRequest())
			var coded *result.Error
			if !errors.As(err, &coded) || coded.Code() != tc.code {
				t.Fatalf("error = %v, want %s", err, tc.code)
			}
			if strings.Contains(err.Error(), loginPassword) {
				t.Fatal("error contains the password")
			}
		})
	}
}

func TestRegistryLoginClientRefusesInvalidLoginBeforeSSH(t *testing.T) {
	target, dir := permissionsClientFixture(t)
	ssh := &permissionsSSH{}
	for _, request := range []RegistryLoginRequest{
		{Registry: "ghcr.io/team", Username: "robot", Password: []byte("x")},
		{Registry: "ghcr.io", Username: "", Password: []byte("x")},
		{Registry: "ghcr.io", Username: "robot", Password: nil},
		{Registry: "ghcr.io", Username: "robot", Password: []byte("a\nb")},
	} {
		if _, err := (RegistryLoginClient{Runner: ssh}).Call(t.Context(), target, dir, "operator@fixture", request); err == nil {
			t.Fatal("invalid login accepted")
		}
	}
	if ssh.calls != 0 {
		t.Fatal("ssh ran for an invalid login")
	}
}
