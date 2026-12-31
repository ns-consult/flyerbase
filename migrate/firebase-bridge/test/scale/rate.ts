// Mirrors writes that come at a given rate, for the figures in the README ("How
// fast it is"):
//
//   npm run build && FLYERBASE_TEST_PG=postgres://… node dist/test/scale/rate.js [SECONDS] [RATE,…]
//
// Flyerbase is a real one. The triggers run in this process, and Firestore's
// part is made up: an event is there at once, and a manifest costs no time.
import { pathToFileURL } from "node:url";
import { Flyerbase } from "@flyerbase/web";
import { Mirror, applyGroup, normTime, type Change, type Group, type GroupMember, type GroupSource } from "../../src/index.js";
import { startEmulator, token, type Emulator } from "../emulator.js";

export interface RateFigures {
  /** Documents written a second in Firestore, and in how many at once. */
  rate: number;
  groupSize: number;
  /** Documents that Flyerbase had a second, from the first commit to the last arrival. */
  mirrored: number;
  /** Seconds from a document's commit until its trigger was done. */
  lagP50: number;
  lagP99: number;
  lagMax: number;
  /** Triggers that failed and were delivered again. */
  again: number;
}

/** The transactions that Firestore has committed, and what each document holds. */
class Commits implements GroupSource {
  private readonly groups = new Map<string, Group & { time: string }>(); // by the document it wrote last
  private readonly docs = new Map<string, GroupMember>();
  commit(id: string, paths: string[], data: Record<string, unknown>, time: string): void {
    const g = { id, paths, deletes: [], time };
    for (const path of paths) {
      this.groups.set(path, g);
      this.docs.set(path, { path, exists: true, data, updateTime: time });
    }
  }
  async manifest(path: string, time: string) {
    const g = this.groups.get(path);
    return g?.time === time ? g : undefined;
  }
  async manifests() {
    return [];
  }
  async getAll(paths: string[]) {
    return paths.map((p) => this.docs.get(p) ?? { path: p, exists: false });
  }
}

/** At most n at once; the others wait their turn. */
class Slots {
  private readonly waiting: (() => void)[] = [];
  constructor(private free: number) {}
  async run<T>(fn: () => Promise<T>): Promise<T> {
    if (this.free > 0) this.free--;
    else await new Promise<void>((r) => this.waiting.push(r));
    try {
      return await fn();
    } finally {
      const next = this.waiting.shift();
      if (next) next();
      else this.free++;
    }
  }
}

/** Writes rate documents a second for a time, groupSize at once, over a ring of documents. */
export async function run(emu: Emulator, rate: number, seconds: number, groupSize: number, name: string): Promise<RateFigures> {
  const db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  const mirror = new Mirror({ db });
  const source = new Commits();
  // As many as one instance of a Cloud Function takes by default.
  const instance = new Slots(80);
  const ring = Math.max(groupSize, Math.floor((rate * 5) / groupSize) * groupSize); // each document is written every 5 seconds
  const commits = Math.max(1, Math.floor((rate * seconds) / groupSize));
  const lags: number[] = [];
  let again = 0;
  const deliver = async (change: Change, committed: number) => {
    for (;;) {
      try {
        await instance.run<unknown>(() => (groupSize > 1 ? applyGroup(source, mirror, change) : mirror.apply(change)));
        break;
      } catch (e) {
        if (++again > commits) throw e;
        await new Promise((r) => setTimeout(r, 100));
      }
    }
    lags.push((Date.now() - committed) / 1000);
  };
  const start = Date.now();
  const running: Promise<void>[] = [];
  for (let k = 0; k < commits; k++) {
    const at = start + (k * groupSize * 1000) / rate;
    const wait = at - Date.now();
    if (wait > 0) await new Promise((r) => setTimeout(r, wait));
    const committed = Date.now();
    // Whole microseconds, as Firestore's are, and no two alike.
    const time = normTime(new Date(committed)).replace(/\d{6}Z$/, `${String(k % 1000).padStart(3, "0")}000Z`);
    const paths = Array.from({ length: groupSize }, (_, i) => `items/${name}-${(k * groupSize + i) % ring}`);
    const data = { title: `Write ${k}`, n: k, owner: "user-1", body: "x".repeat(200) };
    if (groupSize > 1) source.commit(`${name}-${k}`, paths, data, time);
    for (const path of paths) running.push(deliver({ path, data, time, origin: "user:u1" }, committed));
  }
  await Promise.all(running);
  const took = (Date.now() - start) / 1000;
  lags.sort((a, b) => a - b);
  const at = (q: number) => Math.round(lags[Math.min(lags.length - 1, Math.floor(q * lags.length))] * 1000) / 1000;
  return { rate, groupSize, mirrored: Math.round(lags.length / took), lagP50: at(0.5), lagP99: at(0.99), lagMax: at(1), again };
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  const seconds = Number(process.argv[2] ?? 30);
  const rates = (process.argv[3] ?? "50,100,200,400,800").split(",").map(Number);
  const emu = await startEmulator();
  try {
    for (const groupSize of [1, 5]) for (const rate of rates) console.log(JSON.stringify(await run(emu, rate, seconds, groupSize, `${groupSize}-${rate}`)));
  } finally {
    await emu.stop();
  }
}
