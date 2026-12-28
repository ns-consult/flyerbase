// Transactions on the way back (docs/migrating-from-firebase.md, "6. Flip
// writes"): which Flyerbase commits Firestore doesn't have yet, and the
// documents that have to reach it together so that no reader there sees part
// of one.

import { FlyerbaseError, Transaction, transactionLimits, type Data, type DocumentSnapshot, type Flyerbase } from "@flyerbase/web";
import { isBridgeCollection } from "./backfill.js";
import { GroupError, ledgerPath, normTime, readCurrent, type Change } from "./mirror.js";
import { pool } from "./pool.js";

/** One Flyerbase commit: a write on its own, a batch or a transaction. */
export interface Commit {
  /** "" for a write on its own. */
  transactionId: string;
  /** False if the log no longer has all of its writes. */
  complete: boolean;
  /** The commit time, RFC 3339. */
  time: string;
  /** Who wrote it, e.g. "user:abc". */
  origin: string;
  writes: { path: string; version: number }[];
}

/** Reads the commits of a document from Flyerbase's log. */
export interface CommitSource {
  /**
   * The commits that wrote path after a version, oldest first; 0 is the
   * beginning. lost says that the log doesn't reach back that far, so older
   * ones may be missing.
   */
  commits(path: string, after: number): Promise<{ commits: Commit[]; lost: boolean }>;
}

/** The version a commit left a document at; 0 if it didn't write it. */
const versionIn = (c: Pick<Commit, "writes">, path: string) => c.writes.reduce((v, w) => (w.path === path ? Math.max(v, w.version) : v), 0);

/** flyerbaseCommits reads them with the Data API, which lets workloads do so. */
export function flyerbaseCommits(db: Flyerbase): CommitSource {
  interface Page {
    transactions?: (Omit<Commit, "origin"> & { authtype?: string; authid?: string })[];
    more?: boolean;
    lost?: boolean;
  }
  return {
    async commits(path, after) {
      const out: Commit[] = [];
      let lost = false;
      for (let from = after; ; ) {
        let page: Page;
        try {
          page = await db.request<Page>("GET", `/v1/transactions?${new URLSearchParams({ path, after: String(from), limit: "100" })}`);
        } catch (e) {
          if (e instanceof SyntaxError || (e instanceof FlyerbaseError && e.status === 404)) {
            // An unknown route answers in plain text.
            throw new Error("this Flyerbase can't list a document's commits (GET /v1/transactions): upgrade the data service, or turn atomic groups off");
          }
          throw e;
        }
        lost ||= page.lost === true;
        const got = page.transactions ?? [];
        out.push(...got.map(({ transactionId, complete, time, authtype, authid, writes }) => ({ transactionId, complete, time, writes, origin: `${authtype ?? "unknown"}:${authid ?? ""}` })));
        const last = got.length > 0 ? versionIn(got[got.length - 1], path) : from;
        if (!page.more || last <= from) return { commits: out, lost };
        from = last;
      }
    },
  };
}

/** A change on its way to Firestore, with the version of the Flyerbase document it is. */
export interface VersionedChange extends Change {
  version: number;
}

/**
 * The most documents that reach Firestore together: 500, as many as one
 * Flyerbase transaction reads or writes.
 */
export const maxReverseGroupMembers = Math.min(transactionLimits.reads, transactionLimits.writes);

/** Collecting stops here: far more than fits, and still few enough to record. */
const stopAt = 4 * maxReverseGroupMembers;

export interface PendingOptions {
  db: Flyerbase;
  commits: CommitSource;
  /** The version of a document that Firestore has, from the ledger there. */
  mirrored(path: string): Promise<number | undefined>;
  /** Which documents are mirrored back. The bridge's own never are. */
  include?: (path: string) => boolean;
  /** Origins whose writes came from Firestore. */
  echoes: Set<string>;
  /** Names the group in errors. */
  id: string;
  /** Take what is known, although the log lost some of it. */
  unproven?: boolean;
}

/**
 * pendingGroup returns the changes that have to reach Firestore together with
 * those of paths: every commit of a document that Firestore doesn't have yet,
 * the commits of the other documents in those, and so on, each document with
 * the value Flyerbase has now. Firestore then goes from one state Flyerbase
 * held to a later one, whatever order the events come in, and waits for no
 * event that nobody subscribed to.
 *
 * It throws a GroupError when the log no longer says what belongs together,
 * or for more documents than maxReverseGroupMembers.
 */
export async function pendingGroup(paths: string[], opts: PendingOptions): Promise<VersionedChange[]> {
  const { db, id } = opts;
  const include = (p: string) => !isBridgeCollection(p.split("/")[0]) && (opts.include?.(p) ?? true);
  const all = new Set(paths);
  const base = new Map<string, number | undefined>();
  /** The commits of a document that Firestore doesn't have. */
  const open = new Map<string, Commit[]>();
  const unproven = (path: string, why: string) => {
    if (!opts.unproven) throw new GroupError("unproven", [...all], id, `the log no longer has ${why} of ${path}: other documents of its transactions may not be known any more`);
  };
  const look = async (path: string) => {
    if (!base.has(path)) base.set(path, await opts.mirrored(path));
    const since = base.get(path);
    const { commits, lost } = await opts.commits.commits(path, since ?? 0);
    // What the bridge wrote came from Firestore, so Firestore has everything up to there.
    const last = commits.map((c) => opts.echoes.has(c.origin)).lastIndexOf(true);
    const mine = commits.slice(last + 1);
    // A document that Firestore's ledger has no version for was mirrored from
    // there, if Flyerbase's ledger knows it. The log may be shorter than that.
    if (lost && last < 0 && (since !== undefined || !(await readCurrent(db, ledgerPath(path))).exists)) unproven(path, "every commit");
    for (const c of mine) if (!c.complete) unproven(path, `all of transaction ${c.transactionId}`);
    open.set(path, mine);
    for (const w of mine.flatMap((c) => c.writes)) if (include(w.path)) all.add(w.path);
  };
  const tooLarge = () =>
    new GroupError("too_large", [...all], id, `group ${id} hangs together with ${all.size} mirrored documents, and at most ${maxReverseGroupMembers} are written to Firestore at once: write fewer documents in one transaction`);

  const versionOf = (p: string) => versionIn(open.get(p)!.at(-1)!, p);
  for (let attempt = 1; ; attempt++) {
    for (let asked = new Set<string>(); asked.size < all.size; ) {
      if (all.size > stopAt) throw tooLarge();
      const next = [...all].filter((p) => !asked.has(p));
      asked = new Set(all);
      await pool(next, 8, look);
    }
    const want = [...all].filter((p) => open.get(p)!.length > 0);
    if (want.length > maxReverseGroupMembers && !opts.unproven) throw tooLarge();
    const versions = new Map(want.map((p) => [p, versionOf(p)]));
    const docs = await readTogether(db, versions);
    // Was any of them written meanwhile? Then that commit may name more documents.
    if (docs) await pool([...all], 8, look);
    const now = [...all].filter((p) => !open.has(p) || open.get(p)!.length > 0);
    if (docs && now.length === want.length && now.every((p) => open.has(p) && versionOf(p) === versions.get(p))) {
      return docs.map((d) => {
        const c = open.get(d.path)!.at(-1)!;
        return { path: d.path, data: d.exists ? (d.data() as Data) : null, time: normTime(c.time), origin: c.origin, version: versionOf(d.path) };
      });
    }
    if (attempt >= 20) throw new Error(`group ${id}: its documents change faster than they can be read together`);
    await new Promise((r) => setTimeout(r, Math.min(10 * 2 ** attempt, 500) * Math.random()));
  }
}

/** Reads documents at least at these versions, at one point in the log; undefined if one was written meanwhile. */
async function readTogether(db: Flyerbase, versions: Map<string, number>): Promise<DocumentSnapshot[] | undefined> {
  const out: DocumentSnapshot[] = [];
  const paths = [...versions.keys()];
  for (let i = 0; i < paths.length; i += transactionLimits.reads) {
    const tx = new Transaction(db);
    await pool(paths.slice(i, i + transactionLimits.reads), 16, async (p) => void out.push(await tx.get(db.doc(p), { minVersion: versions.get(p) })));
    try {
      await tx.check();
    } catch (e) {
      if (e instanceof FlyerbaseError && e.conflict) return undefined;
      throw e;
    }
  }
  return out;
}
