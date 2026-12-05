import { appendFileSync } from "node:fs";
import { join } from "node:path";
import { compare, command, unchanged, withCleanSource, verifyArtifacts, verifyDirectory, releaseVersion, releaseFiles } from "./build-release.ts";

// The release switch. The owner approved v0.1.77 as the first public tag on 2026-12-05.
// Setting it false stops publication from later commits. It cannot stop a rerun of an
// older commit's CI run, which executes that commit's own copy of this file.
export const publishReleases = true;

const repository = "ShaulLavo/brine";
const apiRoot = `https://api.github.com/repos/${repository}`;

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export function object(value: unknown): Record<string, unknown> {
  if (!isRecord(value)) throw new Error("expected GitHub object");
  return value;
}

async function api(path: string) {
  const token = process.env.GH_TOKEN;
  if (!token) throw new Error("missing GitHub token");
  const response = await fetch(`${apiRoot}${path ? `/${path}` : ""}`, {
    headers: { Authorization: `Bearer ${token}`, Accept: "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28" },
    signal: AbortSignal.timeout(30_000),
  });
  const raw = await boundedBody(response);
  const value = parseJSON(raw);
  return { status: response.status, value };
}

async function boundedBody(response: Response) {
  const reader = response.body?.getReader();
  if (!reader) return "";
  try { return await readBody(reader, response.headers.get("content-length")); }
  catch (error) {
    await reader.cancel().catch(() => {});
    throw error;
  } finally { reader.releaseLock(); }
}

async function readBody(reader: ReadableStreamDefaultReader<Uint8Array>, length: string | null) {
  const cap = 1024 * 1024;
  if (length !== null && Number(length) > cap) throw new Error("GitHub response exceeds 1 MiB");
  const chunks: Uint8Array[] = [];
  let bytes = 0;
  while (true) {
    const chunk = await reader.read();
    if (chunk.done) break;
    bytes += chunk.value.byteLength;
    if (bytes > cap) throw new Error("GitHub response exceeds 1 MiB");
    chunks.push(chunk.value);
  }
  return Buffer.concat(chunks, bytes).toString("utf8");
}

function parseJSON(raw: string): unknown {
  if (!raw) return null;
  try { return JSON.parse(raw); }
  catch { throw new Error("invalid GitHub JSON response"); }
}

async function readAPI(path: string) {
  const result = await api(path);
  if (result.status !== 200) throw new Error(`GitHub read failed with HTTP ${result.status}`);
  return object(result.value);
}

// Publication runs only from a main push of the canonical repository, at the exact pushed commit.
export function releaseContext(env = process.env, cwd?: string) {
  const sha = env.GITHUB_SHA ?? "";
  if (env.GITHUB_REPOSITORY !== repository || !/^[0-9a-f]{40}$/.test(sha)) throw new Error("release requires the canonical repository and exact source SHA");
  if (env.GITHUB_EVENT_NAME !== "push" || env.GITHUB_REF !== "refs/heads/main") throw new Error("release requires a push to main");
  return { ...releaseVersion(cwd), sha };
}

type Observation = { status: number; value: unknown };

function absent(result: Observation) {
  return result.status === 404 && isRecord(result.value) && result.value.message === "Not Found";
}

function versionAt(revision: string) {
  const version = command(["git", "show", `${revision}:internal/cli/root.go`]).match(/^const Version = "([^"]+)"$/m)?.[1];
  if (!version) throw new Error("push base has no readable cli.Version; refusing to guess whether this push bumps it");
  return version;
}

// Only the push that changes cli.Version releases it. A later push still carrying the same
// version must never take the tag, so the push base has to be a real ancestor we can read.
export function bumpsVersion(base: string, context: ReturnType<typeof releaseContext>) {
  if (!/^[0-9a-f]{40}$/.test(base) || /^0+$/.test(base)) throw new Error("push base is missing; refusing to guess whether this push bumps cli.Version");
  try { command(["git", "merge-base", "--is-ancestor", base, context.sha]); }
  catch { throw new Error("push base is not an ancestor of this commit; refusing to guess whether this push bumps cli.Version"); }
  return versionAt(base) !== context.version;
}

function namedRelease(value: unknown, tag: string) {
  const entry = object(value);
  if (typeof entry.tag_name !== "string" || typeof entry.draft !== "boolean") throw new Error("release list entry is malformed");
  return entry.tag_name === tag ? entry : null;
}

// Decide from the release list and tag observations whether this commit publishes its version.
// A published release means the version already shipped. A draft with the tag name (for example
// an interrupted gh release create) stops for manual inspection. A tag without a release must
// already name this commit; a tag anywhere else, or any unclear answer, refuses.
export function releaseDecision(releases: Observation, tagRef: Observation, sha: string, tag: string) {
  if (releases.status !== 200 || !Array.isArray(releases.value)) throw new Error("release list lookup failed; refusing to guess");
  const matches = releases.value.map(value => namedRelease(value, tag)).filter(entry => entry !== null);
  if (matches.some(entry => entry.draft)) throw new Error(`a draft release named ${tag} exists, probably from an interrupted publish; inspect it by hand before any rerun`);
  if (matches.length > 0) return false;
  if (absent(tagRef)) return true;
  if (tagRef.status !== 200) throw new Error("tag lookup failed; refusing to guess");
  const target = object(object(tagRef.value).object);
  if (target.type !== "commit" || target.sha !== sha) throw new Error("tag exists at another commit; refusing to publish");
  return true;
}

async function allReleases(): Promise<Observation> {
  const entries: unknown[] = [];
  for (let page = 1; ; page++) {
    const result = await api(`releases?per_page=100&page=${page}`);
    if (result.status !== 200 || !Array.isArray(result.value)) return result;
    entries.push(...result.value);
    if (result.value.length < 100) return { status: 200, value: entries };
  }
}

async function observe(context: ReturnType<typeof releaseContext>) {
  await readAPI(""); // A successful repository read rules out a hidden/unauthorized repository 404.
  // Every release, drafts included for a token with push access, so an old draft is never missed.
  const releases = await allReleases();
  const tagRef = await api(`git/ref/tags/${context.tag}`);
  return releaseDecision(releases, tagRef, context.sha, context.tag);
}

async function decide() {
  const context = releaseContext();
  const output = process.env.GITHUB_OUTPUT;
  const publish = await decision(context);
  if (output) appendFileSync(output, `publish=${publish}\n`);
}

async function decision(context: ReturnType<typeof releaseContext>) {
  if (!publishReleases) {
    process.stdout.write(`Release publication is switched off (publishReleases in scripts/release.ts); ${context.tag} is not published.\n`);
    return false;
  }
  if (!bumpsVersion(process.env.PUSH_BASE ?? "", context)) {
    process.stdout.write(`This push does not change cli.Version; only the push that bumps it to ${context.version} can publish ${context.tag}.\n`);
    return false;
  }
  if (!await observe(context)) {
    process.stdout.write(`${context.tag} is already released.\n`);
    return false;
  }
  process.stdout.write(`Publishing ${context.tag} from ${context.sha}.\n`);
  return true;
}

async function publish(directory: string) {
  if (!publishReleases) throw new Error("release publication is switched off");
  return withCleanSource(async snapshot => {
    const context = releaseContext();
    if (snapshot.head !== context.sha) throw new Error("checkout does not match clean workflow source");
    await verifyArtifacts(directory, snapshot);
    if (!bumpsVersion(process.env.PUSH_BASE ?? "", context)) throw new Error("this push does not change cli.Version; refusing to publish");
    if (!await observe(context)) throw new Error(`${context.tag} is already released`);
    const paths = releaseFiles.map(name => join(directory, name));
    unchanged(snapshot, "release verification");
    // Attempted once. No --clobber, edit or retry here; an interrupted create is inspected by hand.
    command(["gh", "release", "create", context.tag].concat(paths, ["--repo", repository, "--target", context.sha, "--title", `Brine ${context.tag}`, "--notes", `Brine ${context.tag} from ${context.sha}. Verify attestations and SHA256SUMS as described in docs/releases.md.`]));
  });
}

async function main() {
  const [mode, first, second] = process.argv.slice(2);
  if (mode === "decide" && !first) { await decide(); return; }
  if (mode === "compare" && first && second) { await compare(first, second); return; }
  if (mode === "verify" && first && !second) { await verifyDirectory(first); return; }
  if (mode === "publish" && first && !second) { await publish(first); return; }
  throw new Error("usage: release.ts decide|compare DIR DIR|verify DIR|publish DIR");
}

if (import.meta.main) {
  try { await main(); }
  catch (error) {
    process.stderr.write(`${error instanceof Error ? error.message : String(error)}\n`);
    process.exitCode = 1;
  }
}
