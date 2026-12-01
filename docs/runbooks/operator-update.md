# Update the Brine host binary

Use the enrolled server's administrator connection. The restricted deploy key
can send Brine operations only.

1. Build the Linux binary for the enrolled host's architecture, or obtain it
   from a verified release. Verify its SHA-256 and version before installing it.
2. Inspect active operations and settle pending host effects. Wait for accepted
   jobs before closing admission.
3. Atomically set `open` to `false` in
   `/var/lib/brine-admission/state.json`. Keep the marker root-owned with mode
   `0644`, and keep the existing `lock` file in place.
4. Acquire an exclusive flock on `/var/lib/brine-admission/lock` to drain the
   admitted requests and workers. Hold it through the replacement.
5. Stage the verified, root-owned executable beside `/usr/local/bin/brine`
   and atomically replace it. Verify the installed bytes and run
   `brine host init-store --check` as the enrolled `brine` runner.
6. Confirm the enrolled SSH key still names the fixed `brine host serve`
   forced command. Reopen the marker and release the lock. Check a restricted
   status request from the client.

If a step fails after admission closes, leave it closed while you inspect the
installed binary, control-store version, and journal. A same-schema rollback
uses the same process with the previously verified artifact. A schema mismatch
requires an explicit operator decision before any control data is removed.

The private startup marker accepts the exact fields below.

```json
{"version":1,"open":false}
```
