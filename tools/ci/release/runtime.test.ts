import { afterEach, expect, test } from "bun:test";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { artifacts, cleanupFixtures, commit, git, releaseCommand, releaseFixture } from "./fixture.ts";

afterEach(cleanupFixtures);

function calls(root: string) {
  const path = join(root, "calls");
  return existsSync(path) ? readFileSync(path, "utf8").trim().split("\n") : [];
}

for (const mutation of ["tracked", "untracked", "ignored"]) {
  test(`verification and comparison refuse ${mutation} source changes`, async () => {
    const fixture = releaseFixture();
    const first = await artifacts(fixture);
    const second = await artifacts(fixture, "second");
    if (mutation === "tracked") writeFileSync(join(fixture.checkout, "mise.toml"), "changed");
    if (mutation === "untracked") writeFileSync(join(fixture.checkout, "untracked"), "changed");
    if (mutation === "ignored") {
      writeFileSync(join(fixture.checkout, ".git/info/exclude"), "ignored\n");
      writeFileSync(join(fixture.checkout, "ignored"), "changed");
    }
    const commands = [{ mode: "verify", paths: [first] }, { mode: "compare", paths: [first, second] }];
    for (const command of commands) dirtyRefusal(fixture, command);
  });
}

function dirtyRefusal(fixture: ReturnType<typeof releaseFixture>, command: { mode: string; paths: string[] }) {
  const result = releaseCommand(fixture, command.mode, command.paths);
  expect(result.exitCode).toBe(1);
  expect(result.stderr.toString()).toContain("clean checkout");
}

for (const mode of ["dirty-release", "head-release", "error-dirty-release", "dirty-tag", "head-tag"]) {
  test(`publication keeps source binding through ${mode}`, async () => {
    const fixture = releaseFixture();
    const directory = await artifacts(fixture);
    const result = releaseCommand(fixture, "publish", [directory], mode);
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain("source changed");
    expect(calls(fixture.root)).not.toContain("publish");
  });
}

for (const mode of ["oversized", "oversized-length", "oversized-short-length"]) {
  test(`GitHub ${mode} response stops reading at the byte bound`, async () => {
    const fixture = releaseFixture();
    const directory = await artifacts(fixture);
    const result = releaseCommand(fixture, "publish", [directory], mode);
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain("GitHub response exceeds 1 MiB");
    expect(calls(fixture.root).filter(call => call === "chunk").length).toBeLessThanOrEqual(18);
    expect(calls(fixture.root)).toContain("cancel");
    expect(calls(fixture.root)).not.toContain("publish");
  });
}

test("clean source publishes exactly once and an unknown create is never retried", async () => {
  const fixture = releaseFixture();
  const directory = await artifacts(fixture);
  const result = releaseCommand(fixture, "publish", [directory]);
  expect(result.exitCode).toBe(0);
  expect(calls(fixture.root).filter(call => call === "publish")).toHaveLength(1);
  const args: string[] = JSON.parse(readFileSync(join(fixture.root, "calls.args"), "utf8").trim());
  expect(args.slice(0, 3)).toEqual(["release", "create", fixture.tag]);
  expect(args[args.indexOf("--target") + 1]).toBe(fixture.head);
  expect(args).not.toContain("--clobber");
  const failed = releaseCommand(fixture, "publish", [directory], "clean", { FIXTURE_PUBLISH_FAIL: "1" });
  expect(failed.exitCode).toBe(1);
  expect(calls(fixture.root).filter(call => call === "publish")).toHaveLength(2);
});

test("a tag already at this commit without a release still publishes", async () => {
  const fixture = releaseFixture();
  const directory = await artifacts(fixture);
  expect(releaseCommand(fixture, "publish", [directory], "tag-here").exitCode).toBe(0);
  expect(calls(fixture.root)).toContain("publish");
});

test("switched-off publication refuses before any network read or publisher", async () => {
  const fixture = releaseFixture({ publish: false });
  const directory = await artifacts(fixture);
  const result = releaseCommand(fixture, "publish", [directory]);
  expect(result.exitCode).toBe(1);
  expect(result.stderr.toString()).toContain("switched off");
  expect(calls(fixture.root)).toEqual([]);
  const output = join(fixture.root, "github-output");
  const decided = releaseCommand(fixture, "decide", [], "clean", { GITHUB_OUTPUT: output });
  expect(decided.exitCode).toBe(0);
  expect(decided.stdout.toString()).toContain("switched off");
  expect(readFileSync(output, "utf8")).toBe("publish=false\n");
  expect(calls(fixture.root)).toEqual([]);
});

test("decide reports publish for an unreleased version and skips a released one", () => {
  const fixture = releaseFixture();
  for (const [mode, want] of [["clean", "publish=true\n"], ["existing", "publish=false\n"]]) {
    const output = join(fixture.root, `output-${mode}`);
    const result = releaseCommand(fixture, "decide", [], mode, { GITHUB_OUTPUT: output });
    expect(result.exitCode).toBe(0);
    expect(readFileSync(output, "utf8")).toBe(want);
  }
  for (const mode of ["tag-elsewhere", "tag-annotated"]) {
    const output = join(fixture.root, `output-${mode}`);
    const refused = releaseCommand(fixture, "decide", [], mode, { GITHUB_OUTPUT: output });
    expect(refused.exitCode).toBe(1);
    expect(refused.stderr.toString()).toContain("tag exists at another commit; refusing to publish");
    expect(existsSync(output)).toBe(false);
  }
});

test("a push that does not change cli.Version never publishes, even with the version unreleased", () => {
  const fixture = releaseFixture();
  writeFileSync(join(fixture.checkout, "notes.md"), "docs only\n");
  git(fixture.checkout, "add", "notes.md");
  commit(fixture.checkout, "docs");
  const docs = { ...fixture, base: fixture.head, head: git(fixture.checkout, "rev-parse", "HEAD") };
  const output = join(fixture.root, "output-docs");
  const result = releaseCommand(docs, "decide", [], "clean", { GITHUB_OUTPUT: output });
  expect(result.exitCode).toBe(0);
  expect(result.stdout.toString()).toContain("does not change cli.Version");
  expect(readFileSync(output, "utf8")).toBe("publish=false\n");
  expect(calls(fixture.root)).toEqual([]);
});

test("a push that spans the bump commit with later commits still publishes from its own SHA", () => {
  const fixture = releaseFixture();
  writeFileSync(join(fixture.checkout, "notes.md"), "docs\n");
  git(fixture.checkout, "add", "notes.md");
  commit(fixture.checkout, "docs");
  const spanning = { ...fixture, head: git(fixture.checkout, "rev-parse", "HEAD") };
  const output = join(fixture.root, "output-span");
  expect(releaseCommand(spanning, "decide", [], "clean", { GITHUB_OUTPUT: output }).exitCode).toBe(0);
  expect(readFileSync(output, "utf8")).toBe("publish=true\n");
});

for (const base of ["", "0".repeat(40), "c".repeat(40), "main"]) {
  test(`an unusable push base ${JSON.stringify(base)} refuses before any network read`, () => {
    const fixture = releaseFixture();
    const result = releaseCommand(fixture, "decide", [], "clean", { PUSH_BASE: base });
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain("push base");
    expect(calls(fixture.root)).toEqual([]);
  });
}

test("a draft with the release tag stops both decide and publish for manual inspection", async () => {
  const fixture = releaseFixture();
  const directory = await artifacts(fixture);
  for (const [mode, paths] of [["decide", []], ["publish", [directory]]] as const) {
    const result = releaseCommand(fixture, mode, paths.slice(), "draft");
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain("inspect it by hand");
  }
  expect(calls(fixture.root)).not.toContain("publish");
});

test("a draft beyond the first page of releases still stops decide", () => {
  const fixture = releaseFixture();
  const result = releaseCommand(fixture, "decide", [], "draft-page2");
  expect(result.exitCode).toBe(1);
  expect(result.stderr.toString()).toContain("inspect it by hand");
});

test("a push base whose cli.Version cannot be read refuses instead of counting as a bump", () => {
  const fixture = releaseFixture();
  writeFileSync(join(fixture.checkout, "internal/cli/root.go"), "const Version = `0.1.73`\n");
  git(fixture.checkout, "add", "internal/cli/root.go");
  commit(fixture.checkout, "quoting only");
  const base = git(fixture.checkout, "rev-parse", "HEAD");
  writeFileSync(join(fixture.checkout, "internal/cli/root.go"), 'const Version = "0.1.74"\n');
  git(fixture.checkout, "add", "internal/cli/root.go");
  commit(fixture.checkout, "bump");
  const bumped = { ...fixture, base, head: git(fixture.checkout, "rev-parse", "HEAD") };
  const result = releaseCommand(bumped, "decide", [], "clean");
  expect(result.exitCode).toBe(1);
  expect(result.stderr.toString()).toContain("no readable cli.Version");
  expect(calls(fixture.root)).toEqual([]);
});

test("publish rechecks the bump before creating", async () => {
  const fixture = releaseFixture();
  const directory = await artifacts(fixture);
  const result = releaseCommand(fixture, "publish", [directory], "clean", { PUSH_BASE: fixture.head });
  expect(result.exitCode).toBe(1);
  expect(result.stderr.toString()).toContain("does not change cli.Version");
  expect(calls(fixture.root)).not.toContain("publish");
});

for (const mode of ["tag-elsewhere", "tag-annotated", "existing"]) {
  test(`publication names its refusal for ${mode}`, async () => {
    const fixture = releaseFixture();
    const directory = await artifacts(fixture);
    const result = releaseCommand(fixture, "publish", [directory], mode);
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain(mode === "existing" ? `${fixture.tag} is already released` : "tag exists at another commit");
    expect(calls(fixture.root)).not.toContain("publish");
  });
}

for (const mode of ["existing", "draft", "unknown", "tag-elsewhere", "tag-annotated", "malformed", "stream-error"]) {
  test(`publication refuses ${mode} without publisher or response-body disclosure`, async () => {
    const fixture = releaseFixture();
    const directory = await artifacts(fixture);
    const result = releaseCommand(fixture, "publish", [directory], mode);
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).not.toContain("private body diagnostic");
    expect(calls(fixture.root)).not.toContain("publish");
  });
}

for (const mutation of ["hash-dirty", "hash-head"]) {
  test(`verification and comparison keep source binding during ${mutation}`, async () => {
    const fixture = releaseFixture();
    const first = await artifacts(fixture);
    const second = await artifacts(fixture, "second");
    const mode = mutation === "hash-dirty" ? "verify" : "compare";
    const paths = mode === "verify" ? [first] : [first, second];
    const result = releaseCommand(fixture, mode, paths, mutation);
    expect(result.exitCode).toBe(1);
    expect(result.stderr.toString()).toContain("source changed");
  });
}
