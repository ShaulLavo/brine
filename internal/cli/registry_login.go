package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/ShaulLavo/brine/internal/enroll"
	"github.com/ShaulLavo/brine/internal/registryauth"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
	"github.com/spf13/cobra"
)

type RegistryLoginClient interface {
	Call(context.Context, transport.Target, string, string, enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error)
}

func newRegistryLoginCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	var target, configDir, admin, username string
	cmd := &cobra.Command{
		Use:   "registry-login REGISTRY --username USER --target NAME --admin DEST",
		Short: "Store a registry login on the host, reading the password or token from stdin",
		Long: "Store a registry login on the host through operator admin SSH. The host's image resolver and Podman pulls use it for REGISTRY, an exact host[:port] such as ghcr.io. " +
			"The password or token is read from stdin, never from flags, and is never printed. Run it again to rotate the login. " +
			"Store a read-only scoped token, not an account password: a GHCR fine-grained token with read:packages, or a Docker Hub read-only access token.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !registryauth.ValidRegistry(args[0]) || deps.Stdin == nil || isTerminal(deps.Stdin) {
				return result.New(result.InvalidUsage, nil)
			}
			password, err := readRegistryPassword(cmd.Context(), deps.Stdin)
			defer clear(password)
			if err != nil {
				return err
			}
			request := enroll.RegistryLoginRequest{Registry: args[0], Username: username, Password: password}
			response, err := callRegistryLogin(cmd.Context(), deps, target, configDir, admin, request)
			if err != nil {
				return err
			}
			if modes.enabled() {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), response))
			}
			state := "unchanged"
			if response.Changed {
				state = "stored"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Registry login for %s as %s %s. Plans and pulls for %s now use it.\n", response.Registry, response.Username, state, response.Registry)
			return err
		},
	}
	cmd.Flags().StringVar(&target, "target", "", "Pinned enrolled target")
	cmd.Flags().StringVar(&configDir, "config-dir", "", "Private client target directory")
	cmd.Flags().StringVar(&admin, "admin", "", "Operator admin SSH destination; never the restricted deploy credential")
	cmd.Flags().StringVar(&username, "username", "", "Registry username (not secret)")
	return cmd
}

// readRegistryPassword reads one bounded secret from piped stdin and drops a
// single trailing newline, as `echo "$TOKEN" |` adds one.
func readRegistryPassword(ctx context.Context, input io.Reader) ([]byte, error) {
	raw, err := readSecretInput(ctx, input)
	if err != nil {
		return nil, err
	}
	password := bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
	if len(password) == 0 || len(password) > registryauth.PasswordLimit {
		clear(raw)
		return nil, result.New(result.InvalidUsage, nil)
	}
	return password, nil
}

func callRegistryLogin(ctx context.Context, deps Dependencies, name, dir, admin string, request enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error) {
	if !registryauth.ValidRegistry(request.Registry) || !(registryauth.Credential{Username: request.Username, Password: string(request.Password)}).Valid() {
		return enroll.RegistryLoginResponse{}, result.New(result.InvalidUsage, nil)
	}
	target, dir, err := loadAdminTarget(deps, name, dir, admin)
	if err != nil {
		return enroll.RegistryLoginResponse{}, err
	}
	client := deps.RegistryLoginClient
	if client == nil {
		client = enroll.RegistryLoginClient{}
	}
	return client.Call(ctx, target, dir, admin, request)
}

func newHostRegistryLoginCmd(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "registry-login", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		response, err := executeHostRegistryLogin(cmd.Context(), deps.Stdin, enroll.RegistryLoginHostOperation)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), response))
	}}
}

func executeHostRegistryLogin(ctx context.Context, input io.Reader, execute func(context.Context, enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error)) (enroll.RegistryLoginResponse, error) {
	if input == nil {
		return enroll.RegistryLoginResponse{}, result.New(result.InvalidUsage, nil)
	}
	raw, err := io.ReadAll(io.LimitReader(input, enroll.RegistryLoginLimit+1))
	defer clear(raw)
	if err != nil || len(raw) > enroll.RegistryLoginLimit {
		return enroll.RegistryLoginResponse{}, result.New(result.InvalidUsage, err)
	}
	request, err := enroll.DecodeRegistryLoginRequest(raw)
	if err != nil {
		return enroll.RegistryLoginResponse{}, result.New(result.InvalidUsage, err)
	}
	return execute(ctx, request)
}
