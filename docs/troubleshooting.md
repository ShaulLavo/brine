# Troubleshooting

Find the symptom, read what it means, and follow the fix. Every code below is in the table in [CONTRACTS](CONTRACTS.md#error-codes-and-exit-categories). With `--json`, the code is in `.error.code` and the exit status is the number in the table.

## A mutation timed out or the connection dropped

**Symptom:** `transport_failure` (exit 1) or `interrupted` (exit 130) from `deploy` or `apply`, a lost response from `apply`, or Ctrl-C during either.

Ctrl-C and a dropped SSH session stop only your observer. The operation keeps running on the server. The error message tells you to reconcile before you retry, and that is the rule.

1. Run the same command again:
   - For `brine deploy`, use the same `brine.toml`, target and `--config-dir`. It reads its saved journal and waits for the operation it already started.
   - For `brine apply`, use the same plan ID and `--idempotency-key`. The key finds the existing operation. A new key starts a second one.
2. If you lost an `apply` key, do not guess. Inspect first:

   ```sh
   brine reconcile --target NAME --dry-run
   brine diagnose APP --target NAME
   ```

3. Poll the operation with `brine status --operation OPERATION_ID --target NAME` until its state is terminal.

## An operation ended in `recovery_required`

**Symptom:** exit 6, or an operation whose state is `recovery_required`.

Brine stopped because it could not prove what state the server is in. It never settles that by repeating the mutation.

1. Run `brine diagnose APP --target NAME` and `brine reconcile --target NAME --dry-run`. Both are read-only.
2. Run `brine reconcile --target NAME` to settle interrupted operations, or `brine resolve OPERATION_ID --target NAME` for a terminal operation that needs resolution.
3. Plan again before you change anything else.

`recovery_required` is terminal for that operation. A successful resolve creates a successor and keeps the original record. `brine status --operation OPERATION_ID` names the deciding resolve in the family (`data.resolved_by` in JSON). Once it ends `succeeded` or `rolled_back`, running the same `brine deploy` again continues from live server state.

A `brine deploy` preparation or release step that ended `failed` or `rolled_back` returns `deploy_step_failed` (exit 1) instead. Inspect the operation, fix the cause and run the same command again. If its failure code is `host_recovery_pending`, settle the blocking operation first.

## An apply or resolve failed with `host_recovery_pending`

**Symptom:** a deploy or resolve operation ends `failed` with failure code `host_recovery_pending`, and its events list `recovery_blocker` entries.

Another app, or a host-wide job, has an interrupted operation. A deploy or resolve recovers only its own app, so it stopped before changing anything. Each `recovery_blocker` event names a blocking operation and its app.

1. Run `brine reconcile --target NAME --dry-run` to see what recovery would do.
2. Run `brine reconcile --target NAME` and poll its operation until it succeeds.
3. Retry with a new idempotency key. The refused key returns the same failed operation.
   - For a deploy, apply the plan again. If apply reports a stale plan, review a fresh plan and apply that.
   - For a resolution, run `brine resolve SOURCE_ID --target NAME` against the original source operation, not the refused one. `brine status --operation OPERATION_ID --target NAME` prints the exact command.

## An operation failed with `worker_start_failed`

**Symptom:** a deploy, resolve or reconcile operation ends `failed` with failure code `worker_start_failed`, and its own events include no step. `launch completed` may appear before or after the failure, or not at all, because the launcher journals it independently. A resolution may also list steps it adopted from its source operation.

The detached worker started but could not open a host dependency, so it changed nothing. The failure's `stage` names that dependency:

- `control_store`: the runner's control database could not be opened as a writer.
- `runner_storage`: the protected rootless Podman storage profile or `podman info` check failed.
- `policy`: the operator policy could not be read.
- `runtime`: another part of the worker's runtime could not be composed.

1. Run `brine doctor --target NAME` and `brine diagnose APP --target NAME` to check the host.
2. Repair the dependency named by `stage`.
3. Retry with a new idempotency key. The refused key returns the same failed operation. `brine status --operation OPERATION_ID --target NAME` prints the exact retry. For a reconcile operation, run `brine reconcile --target NAME` again.

`diagnose` reports a refused deploy or resolve under its app, and a refused reconcile as a host finding. A worker that cannot open the control store or read its own operation exits before it can journal anything. That operation stays `queued` or `launch_unknown`, and `brine reconcile` settles it.

## `plan` succeeded but the plan is a conflict

**Symptom:** exit 0, `kind` is `conflict`, and `conflicts` lists codes such as `runtime_unavailable` or `unknown_facts`.

A conflict plan is a normal result that carries no executable changes. Never apply it. `runtime_unavailable` means the host lacks a required runtime (the `field` says which). `unknown_facts` means Brine could not measure something and will not guess. Fix the host or the app definition, then plan again. [Getting started](getting-started.md#preview-a-plan-for-an-unenrolled-host) shows a real conflict plan.

## The operator policy refused the app

**Symptom:** `policy_refused` or `policy_registry_denied`, exit 4.

The message is fixed on purpose and does not say which rule failed. Check the app against the policy by hand:

- The image registry and repository must match an `allowed_registries` prefix.
- Every domain must match `allowed_domains`.
- Every secret reference must appear in `allowed_secrets` for the app.
- Resource requests must fit the `resources` ceilings.
- Database roots must sit under `persistent_roots`.

A fresh enrollment denies all of these. Use `brine permissions plan` for registries and domains. Edit the policy file as root for the rest. See the [configuration reference](reference/configuration.md#operator-policy).

## The registry needs a login

**Symptom:** `registry_credentials_required`, exit 3, from `plan` or `deploy`.

The registry refused anonymous reads, or refused the login stored on the server. Store or rotate the login over the admin connection, with the token on stdin, then plan again:

```sh
printf '%s\n' "$TOKEN" | brine registry-login ghcr.io --username USER --target NAME --admin root@server
```

The token needs read access to the repository. For a Docker Hub image, use `docker.io` as the registry.

## A plan is stale or another operation holds the lock

**Symptom:** `conflict`, exit 5, `retryable: true`.

The plan no longer matches the server, or another operation holds the host lock. Wait for the other operation, then run `brine plan` again and apply the new plan ID. Do not retry the old plan ID.

## `brine rollback` refuses

- `app_not_found` (exit 2): the app has no committed release.
- `release_not_found` (exit 2): the `--release` ID does not belong to that app.
- `rollback_no_op` (exit 5): the target release is already current.

## `brine remove` refuses an app with data

**Symptom:** `removal_preparation_required`, `udp_withdrawal_required`, `plan_stale`, or `persistent_archive_required`.

Removal deletes nothing. For written SQLite data, run `brine restore prepare APP --database NAME --target NAME` for every database, then review `brine remove APP --target NAME` and apply its plan. Unreleased sources also need the exact declaration plan and delivered credential version. If UDP is active, first apply a reviewed release without `[udp]`. An expired point needs preparation or supersession and a new removal plan.

For a `recovery_required` SQLite removal, use `brine archive sqlite inspect ARCHIVE_ID --target NAME`. Before a manifest exists, continuation is unavailable; use `brine archive sqlite resolve OPERATION_ID --abandon --target NAME` only while inspection and fresh source checks allow it. Once runtime cleanup or a rename has occurred, use `--continue`. Continuation freshly verifies the original source. It never prepares or uploads again. The original operation remains recovery-required after its resolver succeeds. Generic `brine resolve` does not resolve these tasks.

`archive_multi_epoch_unsupported` refuses multiple SQLite replica epochs. `removal_bounds_required` needs explicit operator policy bounds, not a caller-supplied override. Unsupported or mixed engines refuse with `persistent_archive_required`.

## `doctor` reports `ssh_password_login`

**Symptom:** `brine doctor --target NAME` lists `ssh_password_login`, or privileged `sshd -T -C user=brine,...` on the host prints `authenticationmethods any`.

The finding comes from the sshd configuration the runner can read, as `sshd -G -T -C user=brine,...` evaluates it when run as the runner. It does not observe the running listener, and an include file the runner cannot read can be skipped without an error. Privileged `sshd -T` on the host is the authority. The brine login is key-only when its effective `AuthenticationMethods` is `publickey` and `PubkeyAuthentication` is `yes`. Hosts enrolled before Brine's policy set these keep their original `/etc/ssh/sshd_config.d/00-brine-brine.conf`, and enrollment never rewrites it in place. Leave that file and the control store alone, and add an operator-owned drop-in that sorts after it:

```sshd_config
# /etc/ssh/sshd_config.d/10-brine-key-only.conf
Match User brine
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PasswordAuthentication no
    KbdInteractiveAuthentication no
Match all
```

Install it as root with mode `0644`, then check it before reloading. Replace `CLIENT_HOST`, `CLIENT_IP`, `SERVER_IP` and `SERVER_PORT` with the values of your real deploy connection, so `Match Host`, `Match Address` and `Match LocalPort` rules are evaluated the way sshd will for that login:

```sh
sudo sshd -t
sudo sshd -T -C user=brine,host=CLIENT_HOST,addr=CLIENT_IP,laddr=SERVER_IP,lport=SERVER_PORT \
  | grep -Ei '^(authenticationmethods|pubkeyauthentication|passwordauthentication|kbdinteractiveauthentication) '
sudo systemctl reload ssh.service
brine status --target NAME
```

Optionally, when the client and host run the same Brine release, also run `brine doctor --target NAME` and confirm `ssh_password_login` is gone. A host on an older release does not report the `ssh_key_only` fact, and a newer client rejects its readiness report. For such a host, the privileged `sshd -T` check and a fresh `brine status` are the verification.

`sshd -T` must print `authenticationmethods publickey` and `pubkeyauthentication yes`. sshd keeps the first value it reads for each setting, so if it prints anything else, a rule that matches the brine user earlier wins. That rule is a `Match` block in `/etc/ssh/sshd_config` or a drop-in sorting before `10-brine-key-only.conf`. Fix that rule rather than adding another file. `brine status` opens a fresh login with the deploy key, which shows that key login still works after the reload.

## A command asks for input or a terminal

- `input_required` (exit 2): the command needs a prompt, but `--no-input`, `--json` or `--jsonl` forbids it. Supply the arguments, or run it in a terminal.
- `brine enroll` needs a terminal and a typed target name, even with `--yes`.
- `tui_terminal_required` and `tui_interactive` (exit 2): `brine tui` needs a real terminal and none of the machine flags.

## A required tool is missing

**Symptom:** `dependency_missing`, exit 3.

Run `brine doctor` for local dependencies only. SSH is required and Git is optional. Use `brine doctor --target NAME` for a bounded read-only host readiness report. A successful response means the report was collected. Read `host.ready` and the unknown reasons before acting. Neither command changes the host.

## The app spec is invalid

**Symptom:** `spec_invalid`, exit 2, from `validate`, `plan`, `deploy` or another command that reads `brine.toml`.

The error names the field, a reason code and the expected shape. With `--json`, read `.error.details.field`, `.error.details.reason` and `.error.details.problem`. For example, `domains` with `spec.required` means the file has no `domains` array; add `domains = ["app.example.com"]`. `spec.unknown_field` never shows the key itself: a top-level key reports `$.[unknown]`, and a key inside a known table keeps that prefix, such as `$.health.[unknown]`. Look for a misspelled or unsupported key in that place. Fix the file and run `brine validate` again. The [configuration reference](reference/configuration.md#app-definition-brinetoml) lists every field.

## `plan` says to choose a target

**Symptom:** `offline_required`, exit 2.

Connected planning needs `--target NAME`. An offline preview needs `--offline` with `--snapshot` and `--policy`.

## `brine logs` returns an error

- `logs_container_unavailable` and `logs_journal_unavailable` (exit 3): the host cannot read that log source. App logs need Podman with the `k8s-file` log driver. Unit logs need readable journals.
- `logs_ownership_refused` (exit 4): logs are readable only for apps that Brine owns.
- `logs_truncated` and `logs_limit_exceeded` (exit 1): request a smaller `--tail`. The limit is 1 to 1000 entries.

## `dispatch_operation_refused`

**Symptom:** exit 4, "The dispatcher operation is not allowed."

The restricted dispatcher on the server refused the request. It accepts only the operations in its allowlist ([D8](DECISIONS.md#d8-agents-manage-the-whole-lifecycle-through-brine-operations-only)), and never lets the client choose a command. Run `brine diagnose` and `brine status --target NAME` to see whether the target answers at all, and check that you pass the same `--target` and `--config-dir` as at enrollment.

## Still stuck

Collect `brine version`, the command, its exit code and the JSON error, and open an issue. Leave out secret values and real credentials. For a security problem, follow [SECURITY.md](../SECURITY.md) instead.
