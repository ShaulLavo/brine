# How to deploy an app to a server

Enroll a Debian 13 server, allow your image and domain, then deploy with one command:

```sh
./brine deploy brine.toml --target mybox --yes
```

`brine deploy` plans the release, applies it with an idempotency key it saves for you, and waits until the release succeeds or fails. If the connection drops, run the same command again and it picks up the same operation.

This guide changes a real server. Enrollment installs packages and an SSH restriction, so read the change list before you confirm it. The commands below follow the code and [CONTRACTS](../CONTRACTS.md). Treat the JSON field paths as the first thing to check if a command surprises you.

You need:

- A Debian 13 server (amd64 or arm64), because enrollment requires systemd 257, cgroup v2 and Debian's Podman 5.4 packages. You must be able to reach it by SSH as root, or as a user with non-interactive sudo.
- A digest-pinned image, or a `[build]` table in `brine.toml` with local `git` and `podman` logged in to your registry. A registry that needs a login on the server also needs `brine registry-login` once, as shown under [Allow your registry and domain](#allow-your-registry-and-domain).
- A DNS name for the app that points at the server.
- A built `brine` binary. See [Getting started](../getting-started.md#build-the-cli).
- `ssh` and `scp` on your machine, because enrollment connects and copies the binary with them. `ssh-keygen` makes the deploy key, `openssl` makes the permission change key, and `jq` reads the JSON output.
- A server whose SSH host key your machine already trusts. Enrollment connects with `StrictHostKeyChecking=yes`, so run `ssh root@server.example.com true` once first and accept the key.
- Outbound HTTPS from the server. Enrollment downloads pinned Litestream on the server and installs missing Debian packages.

## Create a local app definition

In an existing project directory, run the following command. Replace each
uppercase placeholder and use your actual digest-pinned image.

```sh
brine init . --name APP --image IMAGE --container-port PORT --domain DOMAIN
```

Review with `a` then `y`, or use `--yes` to
create only `brine.toml`. Without approval, machine and nonterminal invocations
preview the same content. Existing identical files are unchanged; other paths
are never overwritten. Init makes no host changes and does not check image
availability or host policy. Human output shows a `tui --spec` review as
`Next`, and machine output carries a connected `plan` command as its hint.
After you enroll a target, [deploy the app](#deploy-the-app) instead. See
the [init contract](../CONTRACTS.md#local-initialization).

## What enrollment changes on the server

`brine enroll` is the only command that sets a server up. You run it once per server, over your own admin SSH access. It does the following, in this order of concern:

- **Packages.** Installs whichever of `podman`, `passt`, `caddy`, `uidmap`, `fuse-overlayfs`, `dbus-user-session` and `polkitd` are missing. It never upgrades or removes a package. Caddy is masked before the install and started only after Brine's config is in place, so its default site is never exposed. Podman's `netavark` dependency can enable its DHCP proxy and firewalld-reload units as a package side effect.
- **A runner account.** Creates a user named `brine` with lingering enabled, a root-owned home and a runner-owned state directory. It refuses an existing `brine` account it did not create.
- **The `brine` binary.** Installs it at `/usr/local/bin/brine`. See [Where the server gets its binary](#where-the-server-gets-its-binary).
- **SSH restriction.** Adds `/etc/ssh/sshd_config.d/00-brine-brine.conf`, which makes the `brine` login key-only (no password or keyboard-interactive login), forces it into `brine host serve`, and reloads `ssh.service`. Installs your public deploy key under `/etc/ssh/brine/authorized_keys/brine`, plus a requester identity and an inventory key in `/etc/ssh/brine`.
- **Operator policy.** Installs `/etc/ssh/brine/operator-policy.toml` only if the file does not exist. The default denies every registry, domain and secret.
- **Caddy.** Creates `/etc/caddy/brine/gen-0`, adds one line to the main Caddyfile (`import /etc/caddy/brine/current/*.caddy`), installs a polkit rule that lets the runner reload `caddy.service` and nothing else, then enables and starts Caddy.
- **Tools.** Installs Litestream 0.5.17 under `/opt/brine/litestream` after verifying the download against its pinned SHA-256. Writes `/etc/brine/runner-storage.conf` for rootless Podman storage, plus a boot-time reconcile unit.
- **A journal.** Records what it created in a root-owned journal, so `--undo` removes only what enrollment made.

It makes no firewall, DNS, Tailscale or other-user changes. It refuses to continue if the server is not Debian 13 on amd64 or arm64 with systemd 257, if something other than Caddy listens on port 80 or 443, or if sshd allows `PermitUserEnvironment` or loader-style `AcceptEnv` and `SetEnv` values.

### What it prints before you confirm

Before it changes anything, enrollment connects over admin SSH, runs a read-only inventory, then prints:

1. A numbered list of every change above, with exact paths, modes and, for Litestream, the download URL and checksums.
2. One `Package transaction: install NAME=VERSION` line for each package it would install.
3. The prompt `Type target name "mybox" to confirm:`.

Nothing in the list is applied until you type the target name exactly. To get the inventory and the list, the client first uploads its binary to a private `/tmp/brine-enroll.XXXXXXXX` directory on the server and runs it there. Enrollment attempts to remove that directory after success, decline or failure. If cleanup cannot be confirmed, Brine reports that failure separately and does not replay enrollment.

### Where the server gets its binary

The server never downloads `brine`. There are no release binaries yet. Enrollment copies the binary that is running on your machine to the server with `scp`, and later keeps it at `/usr/local/bin/brine`. That copy is what the forced command runs on every deploy, so the server only works if the binary matches it.

- The binary must be a Linux ELF for the server's architecture. Enrollment reads `uname -m` over SSH and checks the ELF header, and refuses with `host binary architecture does not match the host` or `a Linux ELF host binary is required` otherwise.
- The binary must be built from a clean Git checkout, so it carries the commit it was built from. The server refuses every request but `ping` from a client of another build, and enrollment checks this before it changes the server.
- On a Linux laptop of the same architecture, the `./brine` you built from a clean checkout works as is.
- On macOS, or on a different architecture, cross-build a server binary and pass it with `--host-binary`. Step 2 below shows the command.

Use an admin destination that is `root@host`, or a user with non-interactive `sudo`. Enrollment runs `sudo -n` for a non-root user.

## Enroll the server

1. Create a deploy key. Brine accepts only Ed25519 keys.

   ```sh
   ssh-keygen -t ed25519 -f "$HOME/.ssh/brine-deploy"
   ```

2. If your client is not Linux on the server's architecture, build a matching server binary. For an arm64 server:

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o brine-linux-arm64 ./cmd/brine
   ```

   Use `GOARCH=amd64` for an x86-64 server.

3. Check the policy path, as described in [Find the policy file](#find-the-policy-file). On a fresh server it should not exist yet.

4. Enroll. Use your own admin destination and pick a target name. Add `--host-binary ./brine-linux-arm64` when step 2 applies.

   ```sh
   ./brine enroll root@server.example.com --target-name mybox \
     --deploy-key "$HOME/.ssh/brine-deploy.pub"
   ```

   Brine prints the change list described above and waits. Type the target name to confirm. Enrollment refuses `--json`, `--no-input` and a non-terminal stdin, and `--yes` does not skip the confirmation.

The client saves the target under `brine/targets` inside your user config directory. Pass `--config-dir` to every later command if you chose another directory. To remove the enrollment later, run the same `enroll` command with `--undo`. This also works when the first enrollment failed before a target was saved, and you can run it again if the undo itself stopped.

## Find the policy file

The operator policy is always `/etc/ssh/brine/operator-policy.toml`. The path is fixed in the code, with no environment variable or flag to move it. Check it over admin SSH before you enroll:

```sh
ssh root@server.example.com 'ls -l /etc/ssh/brine/operator-policy.toml'
```

- **No such file** is the normal state for a new server. Enrollment installs the deny-all default there.
- **A file exists** from an earlier setup. Enrollment keeps it and installs nothing, but refuses to continue unless it is a regular file owned by root with mode `0644`, with root-owned parent directories. Read it before you enroll, because it decides what the deploy key can do.

After enrollment, `brine permissions show --target mybox --admin root@server.example.com` prints the current policy hash and allow lists. `--undo` keeps a policy you edited after enrollment.

## Allow your registry and domain

A new enrollment installs a policy that denies every registry, domain and secret. Use the admin connection to allow yours:

```sh
./brine permissions plan --target mybox --admin root@server.example.com \
  --allow-registry ghcr.io/team --allow-domain hello.example.com --json \
  | jq -r .data.plan.id
```

Review the plan, then apply it with a key you generate and keep:

```sh
KEY=$(openssl rand -hex 16)
./brine permissions apply --target mybox --admin root@server.example.com \
  --plan-id PLAN_ID --idempotency-key "$KEY"
```

If the connection drops, run `permissions status` with the same key. Never invent a second key for the same change. This command edits registries, domains, UDP grants and exact per-app secret-reference grants. To allow a secret reference, use a separate reviewed permission plan. See the [configuration reference](../reference/configuration.md#operator-policy).

If the registry needs a login, store it on the server once. Use a read-only scoped token, not your account password: on GHCR a classic PAT with only `read:packages`, on Docker Hub a read-only access token. The token goes on stdin, never in a flag:

```sh
printf '%s\n' "$GHCR_TOKEN" | ./brine registry-login ghcr.io --username USER \
  --target mybox --admin root@server.example.com
```

Planning and pulls for `ghcr.io` then use it. Run the same command with a new token to rotate it. Without a stored login, a private image fails planning with `registry_credentials_required`.

## Deploy the app

1. Write `brine.toml` for your app, or use the one `brine init` made. The [configuration reference](../reference/configuration.md#app-definition-brinetoml) lists every key.

2. Preview the deployment. This reads the server and does not apply changes:

   ```sh
   ./brine deploy brine.toml --target mybox --no-input
   ```

   Brine reads the file, plans against the server and prints the release plan ID, its kind (`create`, `update` or `no-op`), the diff, the image, port and domains, then stops. Without `--no-input`, a terminal asks `Type yes to approve these steps:` after the review.

3. Deploy:

   ```sh
   ./brine deploy brine.toml --target mybox --yes
   ```

   Brine applies the plan, saves the operation ID and waits for the release. On the server, the release checks the container directly, then checks every domain over HTTPS through Caddy, using `[health]` from `brine.toml`. Only then does it commit. A failed check makes Brine attempt a rollback. When the release succeeds, Brine prints `Deployment completed.` along with the operation ID, pinned image digest and routed HTTPS health status, and exits 0.

### Build and push from `brine.toml`

Instead of pinning `image` by hand before every release, replace `image` with a `[build]` table:

```toml
[build]
context = "."
dockerfile = "Dockerfile"
repository = "ghcr.io/team/hello"
```

`context` defaults to `.` and `dockerfile` defaults to `Dockerfile`. Both are relative to the directory holding `brine.toml`. `image` and `[build]` cannot both be set.

With `[build]`, `./brine deploy brine.toml --target mybox --yes`:

1. Checks that the host runs the same Brine build first. If not, it stops with `host_version_mismatch` and prints the exact `brine upgrade` command without running Git or Podman.
2. Reads the host architecture (`amd64` or `arm64`) from `inventory`.
3. Verifies that `context` and `dockerfile` sit inside a Git repository with no uncommitted, staged or untracked changes under those paths.
4. Reuses a previously pushed digest from `<configDir>/builds/` when the target, app, commit SHA, platform and Git-root-relative build inputs match. On a cache miss, requires `--yes` (or interactive approval; `--no-input` and `--json` without `--yes` refuse with `input_required`), exports the committed `HEAD` snapshot via `git archive` (excluding Git-ignored files), builds with `podman build --platform linux/<arch> --iidfile`, pushes that immutable image ID with `podman push` using your local Podman login, and records the pushed digest.
5. Sends a rewritten wire spec with `[build]` removed and `image = "<repository>@sha256:..."` to the host without editing `brine.toml` on disk. `[[files]]` and database `schema` paths still resolve next to `brine.toml`.

Rerunning `brine deploy` on the same commit skips `podman build` and `podman push` and hits the deploy engine's no-op path. `brine validate brine.toml --policy policy.toml` validates `[build]` and checks `build.repository` against `allowed_registries` offline without calling Git or Podman.

4. Check the app and its logs:

   ```sh
   ./brine status hello --target mybox
   ./brine logs hello --target mybox --tail 50
   ```

An app with `[[databases]]` goes through the same command. The review adds data preparation, backup credentials and schema initialization, and the first deploy needs `--backup-credentials FILE` unless the credentials were already delivered. See [Using a database](../using-a-database.md#deploy-with-one-command).

### From a script or an agent

Add `--json --no-input`:

```sh
./brine deploy brine.toml --target mybox --yes --json --no-input
```

stdout carries one JSON envelope. `data.steps` lists each step with its `name` and `complete`, plus `plan_id`, `idempotency_key` and `operation_id` once that step has them. `data.review.release` holds the release plan (`plan_id`, `kind`, `diff`) when one was built. Expect any of these to be absent: a first persistent deploy reviews data preparation before any release plan exists, and an early failure stops before a step gets an ID or key. Without `--yes`, the same command returns only the review and does not apply changes, so an agent can show the review before it deploys. A failure envelope carries the same `data.steps`, so read the operation ID from it when present. When Brine stopped because watching a step's operation failed, that step has `"failed": true`.

Common cases:

| Exit | Code | Meaning | What to do |
| --- | --- | --- | --- |
| 0 | | The release succeeded, or the plan was `no-op` and nothing was applied. | Nothing. |
| 2 | `spec_invalid`, `invalid_usage`, `build_context_dirty` | `brine.toml` or the arguments are invalid, or `[build]` inputs have uncommitted Git changes. | Fix the named field, or commit/clean changes under the build inputs. |
| 1 | `build_failed` | Local `podman build` or `podman push` failed or returned an invalid digest. | Fix the Dockerfile, local Podman login or network and rerun. |
| 4 | `policy_refused` | The operator policy does not allow the image registry or a domain. | [Allow your registry and domain](#allow-your-registry-and-domain). |
| 5 | `conflict` | The plan is a conflict, the server changed after the review, or another `brine deploy` of the same file to the same target is running. | Read the review, fix the input or wait, and run the command again. |
| 1 | `deploy_step_failed` | The data preparation or release ended `failed` or `rolled_back`. Credential delivery and schema initialization return their own typed errors instead. | Run `brine status --operation OPERATION_ID` and `brine logs` to find the cause, fix it, and run the same command again. A `host_recovery_pending` failure code means another operation needs `brine reconcile` first. |
| 6 | `recovery_required` | A step ended `recovery_required`. Brine could not prove the server's state. | Use the [recovery commands](#recover-from-an-uncertain-outcome). Once the resolve ends `succeeded` or `rolled_back`, run the same command again. |
| 130 | `interrupted` | You pressed Ctrl-C, or the wait for one operation ran past 16 minutes. The operation keeps running on the server. | Run the same command again. |

Other typed errors exist, for example `policy_registry_denied` (exit 4), `input_required` (exit 2) and `transport_failure` (exit 1, also returned when an SSH poll hits its deadline). [CONTRACTS](../CONTRACTS.md#error-codes-and-exit-categories) lists every code.

On a nonzero exit after the server accepted an operation, stderr names it:

```text
Inspect unfinished release with: brine status --operation OPERATION_ID --target mybox
```

### Running it again

Brine keeps a private journal of each step's plan ID, idempotency key and operation ID in your client config directory, under `brine/targets/deploys/`, or under `deploys/` in the directory you pass with `--config-dir`. The journal belongs to one target and the exact contents of `brine.toml`, its schema files and its `[[files]]` sources. Run the same command with the same file again and Brine:

- waits for an operation it already started, using the saved key, and never starts a second one;
- starts a fresh attempt after a release that ended `failed` or `rolled_back`;
- stops with exit 6 when a step is `recovery_required`, until a `brine resolve` in that operation's family ends `succeeded` or `rolled_back`. Then it plans again from the server's state: a release the resolve committed needs nothing more, and one it rolled back gets a fresh attempt;
- applies nothing when the new plan is `no-op`, so a repeat of a finished deploy exits 0 and does not apply changes.
- reviews every step again when the operator policy changed after a deploy that finished or ended in a settled failure. A deploy that stopped halfway refuses with `conflict` instead.

Changing `brine.toml` or a file it delivers starts a new journal, and the next run is a new deployment.

## Plan and apply by hand

`brine deploy` is built from three lower-level commands. Use them when your own tooling needs to hold the plan ID, the key or the polling loop:

```sh
./brine plan brine.toml --target mybox --json | jq '{plan_id: .data.plan_id, kind: .data.kind}'
KEY=$(openssl rand -hex 16)
./brine apply PLAN_ID --target mybox --idempotency-key "$KEY" --json
./brine status --operation OPERATION_ID --target mybox --json | jq -r .data.operation.state
```

Apply only a `create` or `update` plan. Apply returns `accepted` and an `operation_id`, which does not mean deployed: poll `status --operation` until the state is `succeeded`, `failed`, `rolled_back` or `recovery_required`, passing the returned `next_cursor` as `--after-cursor` to read only new events. If `apply` loses its response, rerun it with the same plan ID and key. A fresh key starts a second operation. [Automating Brine](agents.md) covers the JSON contract for this loop.

## Change configuration or secrets

Configuration changes made on the server are plans too. Set an environment variable, then apply the plan it returns with `brine apply`:

```sh
./brine config set hello APP_ENV=production --target mybox --json | jq -r .data.plan_id
```

Before storing the first version, the operator can grant its logical reference
through the same admin plan/apply workflow:

```sh
./brine permissions plan --target mybox --admin root@server.example.com \
  --secret-app hello --allow-secret-ref hello-token --json --no-input
./brine permissions apply --target mybox --admin root@server.example.com \
  --plan-id PERMISSION_PLAN_ID --idempotency-key 0123456789abcdef0123456789abcdef \
  --json --no-input
```

Use the returned plan ID and a new stable operation key for each reviewed change.
To revoke only this pair, create a new plan with
`--secret-app hello --revoke-secret-ref hello-token`, then apply it with its own
key. The optional `--app` flag labels the audit record and never replaces `--secret-app`. These
commands accept reference names only. Build the revised client and host binary
from the same source before using the new flags.

Store a secret value from stdin. It never goes in an argument. Then bind it to an environment variable through `config set`:

```sh
printf '%s' "$VALUE" | ./brine secret set hello hello-token --target mybox
./brine config set hello secrets.API_TOKEN=hello-token --target mybox --json | jq -r .data.plan_id
```

`secret set` only stores an unbound version. The reference must appear in the operator policy's `allowed_secrets` for `hello`, and the plan binds it. Rotation creates a new version and a new plan.

## Roll back, stop or remove

Each of these returns a plan. Review it, then apply it with `brine apply` and poll it as in [Plan and apply by hand](#plan-and-apply-by-hand).

```sh
./brine rollback hello --target mybox          # previous known-good release
./brine stop hello --target mybox
./brine start hello --target mybox
./brine remove hello --target mybox
```

Rollback changes the app image and configuration only. It never rewinds a database. `remove` refuses an app with persistent data and returns `persistent_archive_required`.

## Recover from an uncertain outcome

After a timeout, a dropped SSH session or a `recovery_required` state, inspect before you retry:

```sh
./brine diagnose hello --target mybox
./brine reconcile --target mybox --dry-run
```

`diagnose` and `reconcile --dry-run` are read-only. When you are satisfied, run `reconcile` without `--dry-run`, or `brine resolve OPERATION_ID --target mybox` for a terminal `recovery_required` operation. Do not repeat the original mutation with a new key. See [Troubleshooting](../troubleshooting.md).
