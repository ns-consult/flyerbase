// Starts flyerbase-emulator for integration tests. Needs Go and a Postgres
// (FLYERBASE_TEST_PG); tests that use it are skipped without one.
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import path from "node:path";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../../..");

export const pg = process.env.FLYERBASE_TEST_PG;

export interface Emulator {
  url: string;
  /** Data API exchanges so far that did not match docs/schemas/openapi/data-api.openapi.json. */
  mismatches(): Promise<string[]>;
  stop(): Promise<void>;
}

function vectorSpecs(): string {
  const dir = mkdtempSync(path.join(tmpdir(), "flyerbase-sdk-"));
  const file = path.join(dir, "vectors.json");
  writeFileSync(file, JSON.stringify([{ collection: "posts", fields: ["title"], model: "embeddings", dimensions: 64 }]));
  return file;
}

export interface EmulatorOptions {
  /** Commit log shards of the database (ADR-0013); default 1. */
  shards?: number;
  /** Rules under which the role "test" may do anything with `table`, whatever the fields are. */
  anyFields?: boolean;
}

export async function startEmulator(opts: EmulatorOptions = {}): Promise<Emulator> {
  const bin = process.env.FLYERBASE_EMULATOR;
  const args = [
    "-addr",
    "127.0.0.1:0",
    "-pg",
    pg!,
    "-rules",
    path.join(repo, opts.anyFields ? "sdk/web-firestore/test/rules" : "internal/rules/testdata/ruleset"),
    "-types",
    opts.anyFields ? "posts=Post,table=Row" : "posts=Post",
    // Every Data API exchange is checked against the OpenAPI document
    // (issue #151); mismatches() lists the ones that did not match.
    "-check-openapi",
    // A vector index of posts, embedded in process (issue #227).
    "-vectors",
    vectorSpecs(),
    "-shards",
    String(opts.shards ?? 1),
  ];
  const child: ChildProcess = bin
    ? spawn(bin, args, { stdio: ["ignore", "pipe", "inherit"] })
    : spawn("go", ["run", "./cmd/flyerbase-emulator", ...args], { cwd: repo, stdio: ["ignore", "pipe", "inherit"] });
  const lines = createInterface({ input: child.stdout! });
  const [url] = (await Promise.race([
    once(lines, "line"),
    once(child, "exit").then(() => {
      throw new Error("emulator exited");
    }),
  ])) as [string];
  return {
    url,
    async mismatches() {
      const res = await fetch(`${url}/_emulator/openapi-mismatches`);
      return ((await res.json()) as { mismatches: string[] }).mismatches;
    },
    async stop() {
      if (child.exitCode === null) {
        child.kill("SIGTERM");
        await once(child, "exit");
      }
    },
  };
}

/** A bare base64url claims payload, which the emulator accepts as a token. */
export function token(sub: string, claims: Record<string, unknown> = {}): string {
  return Buffer.from(JSON.stringify({ sub, ...claims })).toString("base64url");
}
