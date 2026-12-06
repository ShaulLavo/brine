import { expect, test } from "bun:test";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync, readFileSync } from "node:fs";
import { YAML } from "bun";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { object, releaseContext, releaseDecision } from "../../../scripts/release.ts";
import { releaseVersion, source } from "../../../scripts/build-release.ts";

const sha = "a".repeat(40);
const context = { GITHUB_REPOSITORY: "ShaulLavo/brine", GITHUB_SHA: sha, GITHUB_EVENT_NAME: "push", GITHUB_REF: "refs/heads/main" };
const notFound = { status: 404, value: { message: "Not Found" } };

test("the checked-out version is a plain release version and names its tag", () => {
  const { version, tag } = releaseVersion();
  expect(version).toMatch(/^[0-9]+\.[0-9]+\.[0-9]+$/);
  expect(tag).toBe(`v${version}`);
});

test("only a main push of the canonical repository at an exact SHA can release", () => {
  expect(releaseContext(context).sha).toBe(sha);
  for (const changed of [{ GITHUB_EVENT_NAME: "pull_request" }, { GITHUB_EVENT_NAME: "workflow_dispatch" }, { GITHUB_REF: "refs/heads/topic" }, { GITHUB_REF: "refs/tags/v0.1.77" }, { GITHUB_REPOSITORY: "other/brine" }, { GITHUB_SHA: "main" }]) {
    expect(() => releaseContext({ ...context, ...changed })).toThrow();
  }
});

test("a suffixed version never releases", () => {
  const root = mkdtempSync(join(tmpdir(), "brine-release-version-"));
  try {
    mkdirSync(join(root, "internal/cli"), { recursive: true });
    writeFileSync(join(root, "internal/cli/root.go"), 'const Version = "0.1.77"\n');
    expect(releaseContext(context, root).tag).toBe("v0.1.77");
    writeFileSync(join(root, "internal/cli/root.go"), 'const Version = "0.1.77-dev"\n');
    expect(() => releaseContext(context, root)).toThrow(/MAJOR\.MINOR\.PATCH/);
  } finally { rmSync(root, { recursive: true, force: true }); }
});

test("a published release skips; a draft, a tag elsewhere or an unclear answer refuses", () => {
  const tag = "v0.1.77";
  const none = { status: 200, value: [{ tag_name: "v0.1.76", draft: false }] };
  const commitHere = { status: 200, value: { object: { type: "commit", sha } } };
  expect(releaseDecision(none, notFound, sha, tag)).toBe(true);
  expect(releaseDecision({ status: 200, value: [] }, notFound, sha, tag)).toBe(true);
  expect(releaseDecision({ status: 200, value: [{ tag_name: tag, draft: false }] }, notFound, sha, tag)).toBe(false);
  expect(() => releaseDecision({ status: 200, value: [{ tag_name: tag, draft: true }] }, notFound, sha, tag)).toThrow(/inspect it by hand/);
  expect(() => releaseDecision({ status: 200, value: [{ tag_name: tag, draft: true }, { tag_name: tag, draft: false }] }, notFound, sha, tag)).toThrow(/inspect it by hand/);
  expect(releaseDecision(none, commitHere, sha, tag)).toBe(true);
  expect(() => releaseDecision(none, { status: 200, value: { object: { type: "commit", sha: "b".repeat(40) } } }, sha, tag)).toThrow(/another commit/);
  expect(() => releaseDecision(none, { status: 200, value: { object: { type: "tag", sha } } }, sha, tag)).toThrow(/another commit/);
  for (const status of [0, 401, 403, 404, 429, 500]) {
    expect(() => releaseDecision({ status, value: [] }, notFound, sha, tag)).toThrow();
  }
  for (const status of [0, 401, 403, 429, 500]) {
    expect(() => releaseDecision(none, { status, value: { message: "Not Found" } }, sha, tag)).toThrow();
  }
  for (const value of [{}, null, [null], [{ draft: false }], [{ tag_name: tag }]]) {
    expect(() => releaseDecision({ status: 200, value }, notFound, sha, tag)).toThrow();
  }
  expect(() => releaseDecision(none, { status: 404, value: {} }, sha, tag)).toThrow();
});

test("receipt source is actual Git source, never a caller-supplied SHA", () => {
  expect(source().head).toMatch(/^[a-f0-9]{40}$/);
});

test("the release job runs after the complete gate on main pushes only, with scoped write permissions", () => {
  const workflow = object(YAML.parse(readFileSync(new URL("../../../.github/workflows/ci.yml", import.meta.url), "utf8")));
  expect(workflow.permissions).toEqual({ contents: "read" });
  const jobs = object(workflow.jobs);
  for (const [name, job] of Object.entries(jobs)) checkJob(name, job);
  const release = object(jobs.release);
  expect(release.needs).toBe("gate");
  expect(release.if).toBe("${{ !cancelled() && needs.gate.result == 'success' && github.event_name == 'push' && github.ref == 'refs/heads/main' && github.repository == 'ShaulLavo/brine' }}");
  // One group per commit: a newer push never cancels a distinct pending bump.
  expect(release.concurrency).toEqual({ group: "brine-release-${{ github.sha }}", "cancel-in-progress": false });
  const steps = array(release.steps).map(object);
  const decide = steps.findIndex(step => step.id === "decide");
  expect(steps[decide]?.run).toBe("bun scripts/release.ts decide");
  expect(object(steps[decide]?.env).PUSH_BASE).toBe("${{ github.event.before }}");
  expect(object(steps.at(-1)?.env).PUSH_BASE).toBe("${{ github.event.before }}");
  for (const step of steps.slice(decide + 1)) expect(step.if).toBe("steps.decide.outputs.publish == 'true'");
  expect(steps.filter(step => typeof step.run === "string" && step.run.includes("build-release.sh"))).toHaveLength(1);
  const build = steps.findIndex(step => step.run === 'bash scripts/build-release.sh "$RUNNER_TEMP/release"');
  const attestIndex = steps.findIndex(step => typeof step.uses === "string" && step.uses.startsWith("actions/attest-build-provenance@"));
  expect(decide).toBeLessThan(build);
  expect(build).toBeLessThan(attestIndex);
  expect(attestIndex).toBe(steps.length - 2);
  const attest = steps[attestIndex];
  const subjects = object(object(attest).with)["subject-path"];
  if (typeof subjects !== "string") throw new Error("missing attestation subjects");
  expect(subjects.trim().split("\n").map(line => line.split("/").at(-1))).toEqual([
    "brine-linux-amd64", "brine-linux-arm64", "brine-darwin-amd64", "brine-darwin-arm64", "THIRD_PARTY_NOTICES.txt", "receipt.json", "SHA256SUMS",
  ]);
  expect(object(steps.at(-1)).run).toBe('bun scripts/release.ts publish "$RUNNER_TEMP/release"');
});

function array(value: unknown): unknown[] {
  if (!Array.isArray(value)) throw new Error("expected array");
  return value;
}

function checkJob(name: string, value: unknown) {
  const job = object(value);
  if (name !== "release") expect(JSON.stringify(job)).not.toMatch(/"(?:id-token|attestations)":"write"|"contents":"write"/);
  if (name !== "release") return;
  expect(job.permissions).toEqual({ contents: "write", "id-token": "write", attestations: "write" });
  for (const step of array(job.steps)) checkStep(step);
}

function checkStep(value: unknown) {
  const step = object(value);
  if (typeof step.uses !== "string") return;
  expect(step.uses).toMatch(/@[a-f0-9]{40}$/);
  if (!step.uses.startsWith("actions/checkout@")) return;
  expect(step).toHaveProperty("with.ref", "${{ github.sha }}");
  expect(step).toHaveProperty("with.persist-credentials", false);
}
