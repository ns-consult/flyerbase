// Starts flyerbase-emulator for integration tests. Needs Go and a Postgres
// (FLYERBASE_TEST_PG); tests that use it are skipped without one.
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import path from "node:path";

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../../..");

export const pg = process.env.FLYERBASE_TEST_PG;

export interface Emulator {
  url: string;
  stop(): Promise<void>;
}

export async function startEmulator(): Promise<Emulator> {
  const bin = process.env.FLYERBASE_EMULATOR;
  const args = [
    "-addr",
    "127.0.0.1:0",
    "-pg",
    pg!,
    "-rules",
    path.join(repo, "internal/rules/testdata/ruleset"),
    "-types",
    "posts=Post",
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
    async stop() {
      if (child.exitCode === null) {
        child.kill("SIGTERM");
        await once(child, "exit");
      }
    },
  };
}

/** A bare base64url claims payload, which the emulator accepts as a token. */
export function token(sub: string): string {
  return Buffer.from(JSON.stringify({ sub })).toString("base64url");
}
