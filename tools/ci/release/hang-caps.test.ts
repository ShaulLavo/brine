import { expect, test } from "bun:test";
import { Glob } from "bun";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const helpers = resolve(import.meta.dir, "..");

// A fixed kill limit on a child turns host load into a test failure. `bun test --timeout`
// in scripts/check.sh is the hang cap, and it also kills a child of a spawnSync call.
test("helper tests leave child processes to the suite hang cap", () => {
  const limited = Array.from(new Glob("**/*.ts").scanSync(helpers))
    .filter(path => /\btimeout:\s*[\d_]+/.test(readFileSync(resolve(helpers, path), "utf8")));
  expect(limited).toEqual([]);
});
