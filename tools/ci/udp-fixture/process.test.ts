import { expect, test } from "bun:test";
import { inspectProcessIdentity } from "../../../scripts/publish-udp-fixture.ts";
import { withFakeDocker } from "./fake-docker.ts";

const valid = "PID UID GID COMMAND\n21017 65532 65532 /udp-echo-server\n";
const docker = `case "$*" in
  'top brine-udp-process-test -eo pid,uid,gid,args') printf '%s' "$PROCESS_IDENTITY" ;;
  *) printf "Error response from daemon: Couldn't find PID field in ps output\\n" >&2; exit 1 ;;
esac`;

test.serial("runtime process qualification supplies Docker's required PID column and verifies one non-root server", async () => {
  await withFakeDocker(docker, { PROCESS_IDENTITY: valid }, () => {
    expect(inspect()).toBe(valid.trim());
  });
  for (const output of rejectedListings()) {
    await withFakeDocker(docker, { PROCESS_IDENTITY: output }, () => {
      expect(inspect).toThrow("Running process must");
    });
  }
});

function inspect(): string {
  return inspectProcessIdentity("brine-udp-process-test");
}

function rejectedListings(): string[] {
  return [
    "", "PID UID GID COMMAND\n", valid + "21018 65532 65532 /udp-echo-server\n",
    valid.replace("21017", "0"), valid.replace("21017", "unknown"),
    valid.replace("65532 65532", "0 65532"), valid.replace("65532 65532", "65532 0"),
    valid.replace("65532 65532", "nobody nogroup"),
    valid.replace("/udp-echo-server", "/bin/sh"), valid.replace("/udp-echo-server", "/udp-echo-server-other"),
    valid.replace("PID UID GID COMMAND", "UID GID PID COMMAND"),
  ];
}
