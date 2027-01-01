// Starts flyerbase-emulator with the bridge test rules. Needs Go and a
// Postgres (FLYERBASE_TEST_PG); tests that use it are skipped without one.
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import path from "node:path";

const here = path.dirname(fileURLToPath(import.meta.url)); // dist/test
const pkg = path.resolve(here, "../..");
const repo = path.resolve(pkg, "../..");

export const pg = process.env.FLYERBASE_TEST_PG;

export interface Emulator {
  url: string;
  /** The first group of pattern in what it prints or logs at its start. */
  says(pattern: RegExp): Promise<string>;
  stop(): Promise<void>;
}

/** extra are more flags of the emulator. With imported, a directory, it has that ruleset and not the bridge's. */
export async function startEmulator(extra: string[] = [], imported?: string): Promise<Emulator> {
  const bin = process.env.FLYERBASE_EMULATOR;
  const args = [
    "-addr",
    "127.0.0.1:0",
    "-pg",
    pg!,
    ...(imported ? ["-firestore-ruleset", path.join(pkg, imported)] : ["-rules", path.join(pkg, "test/rules")]),
    ...(imported ? [] : ["-types",
    "items=Item,others=Item,_mirror=MirrorEntry,_mirror_conflicts=MirrorConflict,_mirror_backfill=MirrorBackfill,_mirror_parity=MirrorParity,_mirror_origins=MirrorOrigin,_mirror_events=MirrorEvent,_mirror_objects=MirrorObject"]),
    ...extra,
  ];
  const child: ChildProcess = bin
    ? spawn(bin, args, { stdio: ["ignore", "pipe", "pipe"] })
    : spawn("go", ["run", "./cmd/flyerbase-emulator", ...args], { cwd: repo, stdio: ["ignore", "pipe", "pipe"] });
  const lines = createInterface({ input: child.stdout! });
  const printed: string[] = [];
  lines.on("line", (line: string) => printed.push(line));
  const logged = createInterface({ input: child.stderr! });
  logged.on("line", (line: string) => {
    printed.push(line);
    process.stderr.write(`${line}\n`);
    lines.emit("logged");
  });
  const [url] = (await Promise.race([
    once(lines, "line"),
    once(child, "exit").then(() => {
      throw new Error("emulator exited");
    }),
  ])) as [string];
  return {
    url,
    async says(pattern) {
      for (;;) {
        const found = printed.map((line) => pattern.exec(line)?.[1]).find((v) => v !== undefined);
        if (found !== undefined) return found;
        const signal = AbortSignal.timeout(30_000);
        await Promise.race([once(lines, "line", { signal }), once(lines, "logged", { signal })]);
      }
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
export function token(claims: Record<string, unknown>): string {
  return Buffer.from(JSON.stringify(claims)).toString("base64url");
}
