// Compares a very large collection, for the figures in the README ("Parity"):
//
//   npm run build && FLYERBASE_TEST_PG=postgres://… node dist/test/scale/parity.js [DOCUMENTS] [PAGE_SIZE]
//
// Flyerbase is a real one with the documents in Postgres, put there with psql.
// Firestore is made up: its pages cost no time, so the figures are Flyerbase's
// part and the kit's own.
import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";
import { Flyerbase } from "@flyerbase/web";
import { cutoverCheck, parity, type ParitySource, type SourceDoc } from "../../src/index.js";
import { pg, startEmulator, token } from "../emulator.js";

export interface Figures {
  documents: number;
  pageSize: number;
  seconds: number;
  documentsPerSecond: number;
  /** The process's memory at its highest, and before the comparison. */
  peakMB: number;
  beforeMB: number;
  /** What was found, of the twelve differences that were put there. */
  differences: number;
  /** The cutover check, which also asks for each document's subcollections. */
  cutover?: { status: string; seconds: number; documentsPerSecond: number; peakMB: number };
}

const committed = "2026-12-20T10:00:00.000001Z";
const id = (n: number) => `d${String(n).padStart(19, "0")}`;
const data = (n: number) => ({ title: `Document ${n}`, owner: `user-${n % 1000}`, n, open: n % 2 === 0, tags: ["a", "b"] });

/** A collection of n made-up documents. */
function madeUp(collection: string, n: number): ParitySource {
  const doc = (i: number): SourceDoc => ({ path: `${collection}/${id(i)}`, data: data(i), updateTime: committed });
  const number = (documentId: string) => Number(documentId.slice(1));
  return {
    collections: async () => [],
    ids: async () => Array.from({ length: n }, (_, i) => id(i)),
    page: async (_, after, limit) => {
      const from = after === undefined ? 0 : number(after) + 1;
      return Array.from({ length: Math.max(0, Math.min(limit, n - from)) }, (_, i) => doc(from + i));
    },
    get: async (path) => {
      const i = number(path.slice(collection.length + 1));
      return i < n ? doc(i) : undefined;
    },
  };
}

/** Runs fn and gives its result, its time, and the most memory the process had meanwhile. */
async function measured<T>(fn: () => Promise<T>): Promise<{ out: T; seconds: number; peakMB: number }> {
  let peak = 0;
  const look = () => (peak = Math.max(peak, process.memoryUsage().rss));
  const timer = setInterval(look, 50);
  const start = performance.now();
  try {
    const out = await fn();
    look();
    return { out, seconds: (performance.now() - start) / 1000, peakMB: Math.round(peak / 1e6) };
  } finally {
    clearInterval(timer);
  }
}

export async function run(documents: number, pageSize: number, check: number): Promise<Figures> {
  const schema = `parity_scale_${process.pid}`;
  const psql = (sql: string) => execFileSync("psql", ["-q", "-v", "ON_ERROR_STOP=1", pg!, "-c", sql], { stdio: ["ignore", "inherit", "inherit"] });
  const emu = await startEmulator(["-schema", schema]);
  try {
    // The index for filters is large, and a comparison doesn't use it.
    psql(`DROP INDEX ${schema}.docs_g1_data`);
    const load = (collection: string, n: number) =>
      psql(`INSERT INTO ${schema}.docs_g1 (path, collection, seq, data, create_time, update_time)
        SELECT '${collection}/d' || lpad(n::text, 19, '0'), '${collection}', 0,
          jsonb_build_object('title', 'Document ' || n, 'owner', 'user-' || n % 1000, 'n', n, 'open', n % 2 = 0, 'tags', '["a", "b"]'::jsonb), now(), now()
        FROM generate_series(0, ${n - 1}) n`);
    load("items", documents);
    load("others", check);
    // Twelve differences: four with other content, six that Flyerbase lacks, and two that Firestore lacks.
    const at = (k: number) => Math.floor((documents * (k + 0.5)) / 10);
    for (let k = 0; k < 4; k++) psql(`UPDATE ${schema}.docs_g1 SET data = data || '{"n": -1}' WHERE path = 'items/${id(at(k))}'`);
    for (let k = 4; k < 8; k++) psql(`DELETE FROM ${schema}.docs_g1 WHERE path = 'items/${id(at(k))}'`);
    for (let k = 8; k < 10; k++) psql(`UPDATE ${schema}.docs_g1 SET path = path || 'x' WHERE path = 'items/${id(at(k))}'`);
    psql(`VACUUM ANALYZE ${schema}.docs_g1`);

    const db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    const source = madeUp("items", documents);
    const beforeMB = Math.round(process.memoryUsage().rss / 1e6);
    const p = await measured(() => parity({ source, db, name: "scale", collections: ["items"], subcollections: false, pageSize, lagSeconds: 0, store: false }));
    const figures: Figures = {
      documents, pageSize, seconds: Math.round(p.seconds * 10) / 10, documentsPerSecond: Math.round(documents / p.seconds),
      peakMB: p.peakMB, beforeMB, differences: p.out.total,
    };
    if (check > 0) {
      const c = await measured(() => cutoverCheck({ source: madeUp("others", check), db, name: "scale", scope: ["others"], boundary: new Date().toISOString(), pageSize, lagSeconds: 0 }));
      figures.cutover = { status: c.out.status, seconds: Math.round(c.seconds * 10) / 10, documentsPerSecond: Math.round(check / c.seconds), peakMB: c.peakMB };
    }
    return figures;
  } finally {
    await emu.stop();
    psql(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [documents = 10_000_000, pageSize = 300, check = 100_000] = process.argv.slice(2).map(Number);
  console.log(JSON.stringify(await run(documents, pageSize, check), null, 2));
}
