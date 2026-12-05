import { appendFileSync, writeFileSync } from "node:fs";
import * as filesystem from "node:fs";
import { mock } from "bun:test";
import { spawnSync } from "node:child_process";

function logPath() {
  const path = process.env.FIXTURE_CALLS;
  if (!path) throw new Error("missing fixture log");
  return path;
}
const calls = logPath();
const mode = process.env.FIXTURE_API_MODE ?? "clean";
const sha = process.env.GITHUB_SHA;

function mutation() {
  if (mode.includes("head")) {
    const result = spawnSync("git", ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "moved"]);
    if (result.status !== 0) throw new Error("fixture commit failed");
    return;
  }
  writeFileSync("untracked", "source changed");
}

function oversized() {
  let pulled = 0;
  const body = new ReadableStream<Uint8Array>({
    pull(controller) {
      appendFileSync(calls, "chunk\n");
      controller.enqueue(new Uint8Array(65536));
      if (++pulled === 64) controller.close();
    },
    cancel() { appendFileSync(calls, "cancel\n"); },
  });
  const headers = new Headers();
  if (mode === "oversized-length") headers.set("content-length", "4194304");
  if (mode === "oversized-short-length") headers.set("content-length", "1");
  return new Response(body, { headers });
}

async function response(input: RequestInfo | URL): Promise<Response> {
  const url = String(input);
  appendFileSync(calls, "fetch\n");
  if (url.includes("/releases?")) return releaseResponse(url);
  if (url.includes("/git/ref/tags/")) return tagResponse();
  return Response.json({});
}

function releaseResponse(url: string) {
  if (mode.startsWith("oversized")) return oversized();
  if (mode === "malformed") return new Response("private body diagnostic", { status: 200 });
  if (mode === "stream-error") return new Response(new ReadableStream({ start(controller) { controller.error(new Error("fixture stream stopped")); } }));
  if (mode.endsWith("-release")) mutation();
  if (mode === "error-dirty-release") return Response.json({}, { status: 500 });
  if (mode === "unknown") return Response.json({ message: "Forbidden" }, { status: 403 });
  if (mode === "existing") return Response.json([{ tag_name: "v0.1.74", draft: false }]);
  if (mode === "draft") return Response.json([{ tag_name: "v0.1.74", draft: true }]);
  if (mode === "draft-page2") return pagedDraft(new URL(url).searchParams.get("page"));
  return Response.json([{ tag_name: "v0.1.73", draft: false }]);
}

function pagedDraft(page: string | null) {
  if (page === "1") return Response.json(Array.from({ length: 100 }, (_, i) => ({ tag_name: `v0.0.${i}`, draft: false })));
  if (page === "2") return Response.json([{ tag_name: "v0.1.74", draft: true }]);
  throw new Error(`unexpected release page ${page}`);
}

function tagResponse() {
  if (mode.endsWith("-tag")) mutation();
  if (mode === "tag-elsewhere") return Response.json({ object: { type: "commit", sha: "b".repeat(40) } });
  if (mode === "tag-annotated") return Response.json({ object: { type: "tag", sha } });
  if (mode === "tag-here") return Response.json({ object: { type: "commit", sha } });
  return Response.json({ message: "Not Found" }, { status: 404 });
}

Object.defineProperty(globalThis, "fetch", { value: response });

if (mode.startsWith("hash-")) {
  const original = { ...filesystem };
  mock.module("node:fs", () => ({ ...original, createReadStream: (...args: Parameters<typeof filesystem.createReadStream>) => hashStream(original.createReadStream(...args)) }));
}

function hashStream(stream: ReturnType<typeof filesystem.createReadStream>) {
  stream.once("end", mutation);
  return stream;
}
