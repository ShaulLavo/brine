import { appendFileSync } from "node:fs";
import { join } from "node:path";
import { compare, command, unchanged, withCleanSource, verifyDirectory, releaseVersion, releaseFiles } from "./build-release.ts";

// The release switch. Publication stays off until the owner approves the first public tag.
// Turning it on is a reviewed one-line change, made in the same PR that bumps cli.Version to that tag.
export const publishReleases = false;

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

// Decide from the release and tag observations whether this commit publishes its version.
// An existing release means the version already shipped. A tag without a release must already
// name this commit; a tag anywhere else, or any unclear answer, refuses.
export function releaseDecision(release: Observation, tagRef: Observation, sha: string) {
  if (release.status === 200) return false;
  if (!absent(release)) throw new Error("release lookup failed; refusing to guess");
  if (absent(tagRef)) return true;
  if (tagRef.status !== 200) throw new Error("tag lookup failed; refusing to guess");
  const target = object(object(tagRef.value).object);
  if (target.type !== "commit" || target.sha !== sha) throw new Error("tag exists at another commit; refusing to publish");
  return true;
}

async function observe(context: ReturnType<typeof releaseContext>) {
  await readAPI(""); // A successful repository read rules out a hidden/unauthorized repository 404.
  const release = await api(`releases/tags/${context.tag}`);
  const tagRef = await api(`git/ref/tags/${context.tag}`);
  return releaseDecision(release, tagRef, context.sha);
}

async function decide() {
  const context = releaseContext();
  const publish = publishReleases && await observe(context);
  const output = process.env.GITHUB_OUTPUT;
  if (output) appendFileSync(output, `publish=${publish}\n`);
  if (!publishReleases) process.stdout.write(`Release publication is switched off (publishReleases in scripts/release.ts); ${context.tag} is not published.\n`);
  if (publishReleases && !publish) process.stdout.write(`${context.tag} is already released.\n`);
  if (publish) process.stdout.write(`Publishing ${context.tag} from ${context.sha}.\n`);
}

async function publish(directory: string) {
  if (!publishReleases) throw new Error("release publication is switched off");
  return withCleanSource(async snapshot => {
    const context = releaseContext();
    if (snapshot.head !== context.sha) throw new Error("checkout does not match clean workflow source");
    await verifyDirectory(directory);
    if (!await observe(context)) throw new Error(`${context.tag} is already released`);
    const paths = releaseFiles.map(name => join(directory, name));
    unchanged(snapshot, "release verification");
    // No upload --clobber, edit, delete, or retry: an ambiguous create must be inspected, never replayed.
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
