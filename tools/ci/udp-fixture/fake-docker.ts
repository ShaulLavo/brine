import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

// Runs body with a fake docker first on PATH, then restores the environment it changed.
// It mutates process-wide env, so its callers are test.serial.
export async function withFakeDocker(script: string, env: Record<string, string>, body: () => unknown): Promise<void> {
  const directory = mkdtempSync(join(process.env.TMPDIR ?? "/tmp", "udp-fake-docker-"));
  const saved = Object.fromEntries(Object.keys(env).concat("PATH").map(name => [name, process.env[name]]));
  try {
    writeFileSync(join(directory, "docker"), `#!/bin/sh\n${script}\n`, { mode: 0o700 });
    Object.assign(process.env, env, { PATH: `${directory}:${process.env.PATH}` });
    await body();
  } finally {
    for (const [name, value] of Object.entries(saved)) restoreEnv(name, value);
    rmSync(directory, { recursive: true });
  }
}

function restoreEnv(name: string, value: string | undefined): void {
  if (value !== undefined) {
    process.env[name] = value;
    return;
  }
  delete process.env[name];
}
