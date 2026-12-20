// Starts flyerbase-emulator with the adapter test rules, and connects to the
// Firestore emulator (FIRESTORE_EMULATOR_HOST). Tests skip without them.
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import path from "node:path";

const here = path.dirname(fileURLToPath(import.meta.url)); // dist/test
const pkg = path.resolve(here, "../..");
const repo = path.resolve(pkg, "../..");
export const firestoreHost = process.env.FIRESTORE_EMULATOR_HOST;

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
    path.join(pkg, "test/rules"),
    "-types",
    "posts=Post,table=Row",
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
export function token(claims: Record<string, unknown>): string {
  return Buffer.from(JSON.stringify(claims)).toString("base64url");
}

/** Polls until check passes, for reads after writes (projection lag). */
export async function eventually<T>(read: () => Promise<T>, check: (v: T) => boolean): Promise<T> {
  let v = await read();
  for (let i = 0; i < 150 && !check(v); i++) {
    await new Promise((r) => setTimeout(r, 20));
    v = await read();
  }
  return v;
}
