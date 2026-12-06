import { createHash } from "node:crypto";
import { constants, copyFileSync, createReadStream, existsSync, lstatSync, mkdirSync, openSync, readSync, closeSync, readFileSync, readdirSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { basename, dirname, isAbsolute, join, relative, resolve } from "node:path";
import { spawnSync } from "node:child_process";

export const targets = [
  { os: "linux", arch: "amd64", machine: 62 },
  { os: "linux", arch: "arm64", machine: 183 },
  { os: "darwin", arch: "amd64", machine: 0x01000007 },
  { os: "darwin", arch: "arm64", machine: 0x0100000c },
];
export const artifactNames = targets.map(target => `brine-${target.os}-${target.arch}`);
// The checked-in licence notices for everything the binaries link. tools/ci's
// TestThirdPartyNotices keeps the file current, and CI gates every release.
export const noticesFile = "THIRD_PARTY_NOTICES.txt";
export const releaseFiles = artifactNames.concat([noticesFile, "receipt.json", "SHA256SUMS"]);
const maxReceipt = 16 * 1024;
const root = resolve(import.meta.dir, "..");

export function command(args: readonly string[], cwd = root, env = process.env) {
  const [program, ...rest] = args;
  if (!program) throw new Error("empty command");
  const result = spawnSync(program, rest, { cwd, env, encoding: "utf8", timeout: 15 * 60_000, maxBuffer: 1024 * 1024 });
  if (result.error || result.status !== 0) throw new Error(`${program} failed: ${result.error?.message ?? result.stderr}`);
  return result.stdout.trim();
}

function git(args: readonly string[], cwd = root) {
  return command(["git"].concat(args), cwd);
}

export function source(cwd = root) {
  const head = git(["rev-parse", "HEAD"], cwd);
  const tree = git(["rev-parse", "HEAD^{tree}"], cwd);
  const dirty = git(["status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching"], cwd);
  return { head, tree, dirty };
}

// The checked-out cli.Version is the release: tag v<version>, never a suffixed prerelease.
export function releaseVersion(cwd = root) {
  const version = readFileSync(join(cwd, "internal/cli/root.go"), "utf8").match(/^const Version = "([^"]+)"$/m)?.[1];
  if (!version || !/^[0-9]+\.[0-9]+\.[0-9]+$/.test(version)) throw new Error("cli.Version must be a plain MAJOR.MINOR.PATCH release version");
  return { version, tag: `v${version}` };
}

export function goPin(cwd = root) {
  const pin = readFileSync(join(cwd, "mise.toml"), "utf8").match(/^go = "([0-9]+\.[0-9]+\.[0-9]+)"$/m)?.[1];
  if (!pin) throw new Error("missing exact Go pin in mise.toml");
  return `go${pin}`;
}

function buildEnvironment() {
  return { ...process.env, GOENV: "off", GOTOOLCHAIN: "local", GOWORK: "off", GOFLAGS: "", GOEXPERIMENT: "", CGO_ENABLED: "0", GOAMD64: "v1", GOARM64: "v8.0" };
}

function checkHeader(path: string, target: typeof targets[number]) {
  const buffer = Buffer.alloc(32);
  const fd = openSync(path, "r");
  try { if (readSync(fd, buffer, 0, buffer.length, 0) !== buffer.length) throw new Error("short binary"); }
  finally { closeSync(fd); }
  if (target.os === "linux" && buffer.subarray(0, 6).equals(Buffer.from([127, 69, 76, 70, 2, 1])) && buffer.readUInt16LE(18) === target.machine) return;
  if (target.os === "darwin" && buffer.readUInt32LE(0) === 0xfeedfacf && buffer.readUInt32LE(4) === target.machine) return;
  throw new Error(`wrong executable format: ${path}`);
}

export async function digest(path: string) {
  const stat = lstatSync(path);
  if (!stat.isFile() || stat.size === 0 || stat.size > 256 * 1024 * 1024) throw new Error(`invalid release file: ${path}`);
  const hash = createHash("sha256");
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  return { sha256: hash.digest("hex"), bytes: stat.size };
}

function checkMetadata(path: string, target: typeof targets[number], snapshot: ReturnType<typeof source>, pin: string, env: ReturnType<typeof buildEnvironment>) {
  const metadata = command(["go", "version", "-m", path], root, env);
  const settings = new Set(metadata.split("\n").map(line => line.trim().replace(/^build\t/, "")));
  const required = [`GOOS=${target.os}`, `GOARCH=${target.arch}`, "CGO_ENABLED=0", "-trimpath=true", `vcs.revision=${snapshot.head}`, "vcs.modified=false", `vcs.time=${new Date(Number(git(["show", "-s", "--format=%ct", snapshot.head])) * 1000).toISOString().replace(".000Z", "Z")}`];
  if (!metadata.split("\n")[0]?.endsWith(`: ${pin}`) || required.some(value => !settings.has(value))) throw new Error(`incorrect toolchain or VCS stamp: ${path}`);
  checkHeader(path, target);
}

export function unchanged(before: ReturnType<typeof source>, operation = "the build") {
  const after = source();
  if (before.head !== after.head || before.tree !== after.tree || after.dirty !== "") throw new Error(`source changed during ${operation}`);
}

export async function withCleanSource<T>(work: (snapshot: ReturnType<typeof source>) => Promise<T>): Promise<T> {
  const snapshot = source();
  if (snapshot.dirty) throw new Error("release verification requires a clean checkout, including ignored files");
  try { return await work(snapshot); }
  finally { unchanged(snapshot, "release verification"); }
}

function outputPath(path: string) {
  const output = join(realpathSync(dirname(resolve(path))), basename(resolve(path)));
  const rel = relative(realpathSync(root), output);
  if (!rel || (rel !== ".." && !rel.startsWith("../") && !isAbsolute(rel))) throw new Error("build output must be outside the checkout");
  if (existsSync(output)) throw new Error("build output must not exist");
  return output;
}

export async function build(outputArgument: string) {
  const snapshot = source();
  if (snapshot.dirty) throw new Error("build requires a clean checkout, including ignored files");
  const { version, tag } = releaseVersion();
  const pin = goPin();
  const env = buildEnvironment();
  if (command(["go", "version"], root, env) !== `go version ${pin} linux/amd64`) throw new Error(`requires pinned ${pin} on Linux amd64`);
  const output = outputPath(outputArgument);
  mkdirSync(output);
  let completed = false;
  const cleanup = () => { if (!completed) rmSync(output, { recursive: true, force: true }); };
  const interrupt = () => { cleanup(); process.exit(130); };
  process.once("SIGINT", interrupt);
  process.once("SIGTERM", interrupt);
  try {
    await buildArtifacts({ output, tag, version, snapshot, pin, env });
    unchanged(snapshot);
    completed = true;
  } catch (error) {
    unchanged(snapshot);
    throw error;
  } finally {
    cleanup();
    process.removeListener("SIGINT", interrupt);
    process.removeListener("SIGTERM", interrupt);
  }
}

async function buildArtifacts(options: { output: string; tag: string; version: string; snapshot: ReturnType<typeof source>; pin: string; env: ReturnType<typeof buildEnvironment> }) {
  const { output, tag, version, snapshot, pin, env } = options;
  const artifacts = [];
  for (const target of targets) {
    const name = `brine-${target.os}-${target.arch}`;
    const path = join(output, name);
    command(["go", "build", "-mod=readonly", "-buildvcs=true", "-trimpath", "-ldflags=-s -w", "-o", path, "./cmd/brine"], root, { ...env, GOOS: target.os, GOARCH: target.arch });
    checkMetadata(path, target, snapshot, pin, env);
    artifacts.push({ name, os: target.os, architecture: target.arch, ...await digest(path) });
  }
  checkReportedSource(command([join(output, "brine-linux-amd64"), "version", "--json"]), version, snapshot.head);
  const receipt = JSON.stringify({ schema_version: 1, source_head: snapshot.head, source_tree: snapshot.tree, version, tag, go_version: pin, vcs_modified: false, artifacts }, null, 2) + "\n";
  if (Buffer.byteLength(receipt) > maxReceipt) throw new Error("receipt exceeds 16 KiB");
  writeFileSync(join(output, "receipt.json"), receipt, { flag: "wx" });
  copyFileSync(join(root, noticesFile), join(output, noticesFile), constants.COPYFILE_EXCL);
  writeFileSync(join(output, "SHA256SUMS"), await checksums(output, artifacts), { flag: "wx" });
}

// The binary must claim exactly this version and clean revision, the identity hosts compare.
export function checkReportedSource(output: string, version: string, head: string) {
  const observed: unknown = JSON.parse(output);
  const data = observed && typeof observed === "object" && "ok" in observed && observed.ok === true && "data" in observed ? observed.data : null;
  const expected = { version, source: `${version}+${head}`, revision: head, modified: false };
  if (JSON.stringify(data) !== JSON.stringify(expected)) throw new Error("binary does not report the release version and clean source revision");
}

export async function verifyDirectory(directory: string) {
  return withCleanSource(snapshot => verifyArtifacts(directory, snapshot));
}

export async function verifyArtifacts(directory: string, snapshot: ReturnType<typeof source>) {
  const files = readdirSync(directory).sort();
  if (JSON.stringify(files) !== JSON.stringify(releaseFiles.toSorted())) throw new Error("unexpected release files");
  for (const name of releaseFiles) {
    if (!lstatSync(join(directory, name)).isFile()) throw new Error(`invalid release file: ${name}`);
  }
  if (lstatSync(join(directory, "SHA256SUMS")).size > 4096) throw new Error("oversized SHA256SUMS");
  const receiptFile = join(directory, "receipt.json");
  if (lstatSync(receiptFile).size > maxReceipt) throw new Error("receipt exceeds 16 KiB");
  const raw = readFileSync(receiptFile, "utf8");
  const receipt: unknown = JSON.parse(raw);
  const artifacts = [];
  for (const target of targets) {
    const name = `brine-${target.os}-${target.arch}`;
    const path = join(directory, name);
    checkHeader(path, target);
    artifacts.push({ name, os: target.os, architecture: target.arch, ...await digest(path) });
  }
  const { version, tag } = releaseVersion();
  const expected = { schema_version: 1, source_head: snapshot.head, source_tree: snapshot.tree, version, tag, go_version: goPin(), vcs_modified: false, artifacts };
  if (JSON.stringify(receipt) !== JSON.stringify(expected)) throw new Error("receipt does not match source or artifact bytes");
  if (!readFileSync(join(directory, noticesFile)).equals(readFileSync(join(root, noticesFile)))) throw new Error(`${noticesFile} does not match the source`);
  const sums = await checksums(directory, artifacts);
  if (readFileSync(join(directory, "SHA256SUMS"), "utf8") !== sums) throw new Error("SHA256SUMS does not match release files");
  return sums;
}

// SHA256SUMS lists the binaries, the licence notices, then the receipt.
async function checksums(directory: string, artifacts: readonly { name: string; sha256: string }[]) {
  const extras = [];
  for (const name of [noticesFile, "receipt.json"]) extras.push({ name, ...await digest(join(directory, name)) });
  return artifacts.concat(extras).map(item => `${item.sha256}  ${item.name}\n`).join("");
}

// Local reproducibility check for build script changes: two builds of one commit must match.
export async function compare(first: string, second: string) {
  return withCleanSource(async snapshot => {
    if (await verifyArtifacts(first, snapshot) !== await verifyArtifacts(second, snapshot)) throw new Error("independent rebuild differs");
  });
}

if (import.meta.main) {
  try {
    const output = process.argv[2];
    if (process.argv.length !== 3 || !output) throw new Error("usage: build-release.sh OUTPUT_DIRECTORY");
    await build(output);
  } catch (error) {
    process.stderr.write(`${error instanceof Error ? error.message : String(error)}\n`);
    process.exitCode = 1;
  }
}
