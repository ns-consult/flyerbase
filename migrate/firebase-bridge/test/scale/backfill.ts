// Copies documents with the backfill, for the figures in the README ("How long it takes"):
//
//   npm run build && FLYERBASE_TEST_PG=postgres://… node dist/test/scale/backfill.js [DOCUMENTS] [PER_TRANSACTION,…] [CONCURRENCY]
//
// Flyerbase is a real one. Firestore's pages are made up and cost no time.
import { Flyerbase } from "@flyerbase/web";
import { Mirror, backfill, type Source } from "../../src/index.js";
import { startEmulator, token } from "../emulator.js";

const documents = Number(process.argv[2] ?? 10_000);
const sizes = (process.argv[3] ?? "1,20").split(",").map(Number);
const concurrency = Number(process.argv[4] ?? 8);

const id = (i: number) => String(i).padStart(8, "0");
const source = (name: string): Source => ({
  collections: async () => [],
  ids: async () => [],
  page: async (collection, after, limit) => {
    const from = after === undefined ? 0 : Number(after.split("-")[1]) + 1;
    return Array.from({ length: Math.max(0, Math.min(limit, documents - from)) }, (_, k) => ({
      path: `${collection}/${name}-${id(from + k)}`,
      data: { title: `Document ${from + k}`, n: from + k, owner: "user-1", body: "x".repeat(200) },
      updateTime: "2026-12-01T00:00:00.000001Z",
    }));
  },
});

const emu = await startEmulator();
try {
  const db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  for (const perTransaction of sizes) {
    const name = `t${perTransaction}`;
    const start = Date.now();
    const { counts } = await backfill({ source: source(name), mirror: new Mirror({ db }), name, collections: ["items"], subcollections: false, perTransaction, concurrency });
    const seconds = (Date.now() - start) / 1000;
    console.log(JSON.stringify({ perTransaction, concurrency, documents, seconds, perSecond: Math.round(documents / seconds), counts, rssMB: Math.round(process.memoryUsage().rss / 1e6) }));
  }
} finally {
  await emu.stop();
}
