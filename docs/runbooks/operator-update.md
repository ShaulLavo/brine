# Update the Brine host binary

Use the enrolled server's administrator connection. The restricted deploy key
can send Brine operations only.

1. Build the Linux binary for the enrolled host's architecture, or obtain it
   from a verified release. Verify its SHA-256 and version before installing it.
   Confirm `sqlite3` is available on the host if you plan to run the step 5
   closed-gate query (enrollment does not install the `sqlite3` CLI).
2. Inspect active operations and wait for in-flight jobs before closing
   admission.
3. Atomically set `open` to `false` in
   `/var/lib/brine-admission/state.json`. Keep the marker root-owned with mode
   `0644`, and keep the existing `lock` file in place.
4. Acquire an exclusive flock on `/var/lib/brine-admission/lock` to drain the
   admitted requests and workers. Hold it through the replacement.
5. While holding the exclusive admission lock, inspect accepted-but-unsettled
   operations in the control store directly as the enrolled `brine` runner
   (normal Brine host commands require an open admission marker and will not run
   while `open` is `false` and `/var/lib/brine-admission/lock` is held):

   ```sh
   sudo -u brine sqlite3 'file:/home/brine/.local/state/brine/control.db?mode=ro' \
     "SELECT id, kind, app, state, updated_at FROM operations WHERE state NOT IN ('succeeded','failed','rolled_back','recovery_required') ORDER BY id;"
   ```

   Use `mode=ro` (not `immutable=1`) so committed frames in `control.db-wal` are
   still visible. Because a request can accept and journal a job just before
   step 3 whose worker then sees `open: false`, verify this query returns zero
   rows; if any row exists, either reopen admission to let it settle before
   retrying or reconcile it explicitly after confirming binary compatibility.
6. Stage the verified, root-owned executable with mode `0755` (no hard links)
   beside `/usr/local/bin/brine` and atomically replace it. Enrollment
   verification and untouched-host undo verify the root-owned `0755` executable
   at `/usr/local/bin/brine` directly without editing
   `/etc/brine/enrollment/record.json`. Verify the installed bytes and run
   `brine host init-store --check` as the enrolled `brine` runner.
7. Confirm the enrolled SSH key still names the fixed `brine host serve`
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
