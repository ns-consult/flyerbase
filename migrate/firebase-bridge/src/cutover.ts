// The cutover check: may a slice switch now? The periodic parity job skips
// what changed a moment ago, which is right for monitoring, but a document
// that was skipped was not compared. This check counts whatever it could not
// prove against the switch (docs/migrating-from-firebase.md, "5. Flip reads").

import type { Data, Flyerbase } from "@flyerbase/web";
import { groupReasons, outstandingGroups, type GroupSource } from "./groups.js";
import { conflictCollection, readCurrent } from "./mirror.js";
import { parity, parityCollection, type CollectionCounts, type Difference, type ParityOptions, type Unlisted } from "./parity.js";
import { unknownTime } from "./reverse.js";

/**
 * verified: every document in scope was compared and is equal.
 * different: at least one differs, whether or not the rest was compared.
 * incomplete: none was found to differ, but something was not compared.
 */
export type CutoverStatus = "verified" | "different" | "incomplete";

export interface CutoverOptions extends Omit<ParityOptions, "collections" | "subcollections" | "store" | "boundary"> {
  /** The slice: every collection that switches, with all below it. Nothing is assumed when it is empty. */
  scope: string[];
  /**
   * When writes to the slice were paused, RFC 3339. A Firestore document that
   * was written later is not compared, which makes the check incomplete.
   */
  boundary: string;
  /** Where the slice's transactions are recorded, if they are: none may be outstanding. */
  groups?: GroupSource;
}

/** The result of a check, also stored at cutoverPath(name). */
export interface CutoverReport {
  name: string;
  status: CutoverStatus;
  /** False when something in scope was not compared. */
  complete: boolean;
  /** What stands against switching, in words. */
  reasons: string[];
  scope: string[];
  boundary: string;
  startedAt: string;
  finishedAt: string;
  /** Collections visited, empty ones included. */
  visited: number;
  /** Documents compared, and those that changed too recently to be. */
  compared: number;
  skipped: number;
  /** Changes the bridges hold back and groups they could not mirror. */
  unresolved: number;
  /** When the oldest group that Flyerbase doesn't have whole was committed; "" for none. */
  oldestGroup: string;
  /** Differences found, and up to maxPaths of them. */
  total: number;
  differences: Difference[];
  unlisted: Unlisted[];
  /** When a check of this name last compared everything; "" for never. */
  lastCompleteAt: string;
}

/** Where a check's report is stored. */
export function cutoverPath(name: string): string {
  return `${parityCollection}/cutover-${name}`;
}

/**
 * cutoverCheck compares every document in scope and says whether the slice
 * may switch. Pause its writes first, and let the bridge catch up: the check
 * can tell that a document was written after boundary, but not that one was
 * written after it had been compared.
 *
 * It never throws for a scan that failed: that is an incomplete check. The
 * stored report says incomplete while the check runs, so a check that is
 * interrupted does not leave an older "verified" behind.
 */
export async function cutoverCheck(opts: CutoverOptions): Promise<CutoverReport> {
  const { scope, groups, ...rest } = opts;
  const now = opts.now ?? Date.now;
  const ref = opts.db.doc(cutoverPath(opts.name));
  const before = (await readCurrent(opts.db, ref.path)).data() as CutoverReport | undefined;
  const r: CutoverReport = {
    name: opts.name,
    status: "incomplete",
    complete: false,
    reasons: ["the check has not finished"],
    scope,
    boundary: opts.boundary,
    startedAt: new Date(now()).toISOString(),
    finishedAt: "",
    visited: 0,
    compared: 0,
    skipped: 0,
    unresolved: 0,
    oldestGroup: "",
    total: 0,
    differences: [],
    unlisted: [],
    lastCompleteAt: before?.lastCompleteAt ?? "",
  };
  const save = () => ref.set(r as unknown as Data);
  // Everything written to Flyerbase so far is before this write in the log.
  const { version } = await save();
  const reasons: string[] = [];
  if (scope.length === 0) reasons.push("no collections were declared");
  if (scope.length > 0) {
    try {
      const p = await parity({ ...rest, collections: scope, subcollections: true, store: false, minVersion: version });
      const counts = Object.values(p.collections);
      const sum = (k: keyof CollectionCounts) => counts.reduce((n, c) => n + c[k], 0);
      r.visited = counts.length;
      r.compared = sum("matched") + p.total;
      r.skipped = sum("skipped");
      r.total = p.total;
      r.differences = p.differences;
      r.unlisted = p.unlisted;
      if (r.skipped > 0) reasons.push(`${r.skipped} documents changed too recently, or after the boundary, to be compared`);
      if (!p.complete) reasons.push("a part of the collections could not be listed");
      const missed = scope.filter((c) => !(c in p.collections));
      if (missed.length > 0) reasons.push(`not visited: ${missed.join(", ")}`);
      const inScope = (path: string) => scope.some((c) => path.startsWith(`${c}/`));
      const open = groups ? await outstandingGroups(groups, opts.db, { include: inScope }) : undefined;
      r.oldestGroup = open?.oldest ?? "";
      r.unresolved = open ? open.count + (await blockedChanges(opts.db, version)) : (await blockedChanges(opts.db, version)) + (await groupRecords(opts.db, version));
      if (r.unresolved > 0) reasons.push(`${r.unresolved} changes or groups in ${conflictCollection} are not settled`);
    } catch (e) {
      reasons.push(`the scan failed: ${String(e)}`);
    }
  }
  r.complete = reasons.length === 0;
  if (r.total > 0) reasons.unshift(`${r.total} documents differ`);
  r.status = r.total > 0 ? "different" : r.complete ? "verified" : "incomplete";
  r.reasons = reasons;
  r.finishedAt = new Date(now()).toISOString();
  if (r.complete) r.lastCompleteAt = r.finishedAt;
  await save();
  return r;
}

/** How many changes the reverse bridge holds back, in all slices. */
function blockedChanges(db: Flyerbase, minVersion: number): Promise<number> {
  return db.collection(conflictCollection).where("heldTime", "==", unknownTime).count({ minVersion });
}

/** How many groups could not be mirrored, in all slices. */
function groupRecords(db: Flyerbase, minVersion: number): Promise<number> {
  return db.collection(conflictCollection).where("reason", "in", groupReasons).count({ minVersion });
}

export interface GateOptions {
  /** The collections about to switch; each must be in the report's scope, or below one that is. */
  scope: string[];
  /** The oldest report to accept, in seconds since it finished. Default 900. */
  maxAgeSeconds?: number;
  now?: () => number;
}

/**
 * mayCutOver decides on a stored report. The empty list means yes; otherwise
 * it holds what stands against switching.
 */
export function mayCutOver(r: CutoverReport | undefined, opts: GateOptions): string[] {
  if (!r) return ["no check has run"];
  const out = r.status === "verified" ? [] : [`the last check is ${r.status}`, ...r.reasons];
  if (opts.scope.length === 0) out.push("no collections were declared");
  const missed = opts.scope.filter((c) => !r.scope.some((s) => c === s || c.startsWith(`${s}/`)));
  if (missed.length > 0) out.push(`the check did not cover ${missed.join(", ")}`);
  const age = ((opts.now ?? Date.now)() - Date.parse(r.finishedAt)) / 1000;
  const max = opts.maxAgeSeconds ?? 900;
  if (r.finishedAt && !(age <= max)) out.push(`the check is ${Math.round(age)} seconds old, and ${max} is the most`);
  return out;
}

/** The report as Prometheus text, with no labels: one series each for a check. */
export function cutoverMetrics(r: CutoverReport): string {
  const seconds = (t: string) => (t ? Math.floor(Date.parse(t) / 1000) : 0);
  const gauges: [string, string, number][] = [
    ["ready", "1 when the last check compared everything in scope and found it equal.", r.status === "verified" ? 1 : 0],
    ["complete", "1 when the last check compared everything in scope.", r.complete ? 1 : 0],
    ["compared", "Documents the last check compared.", r.compared],
    ["skipped", "Documents the last check could not compare.", r.skipped],
    ["unresolved", "Changes held back and groups not mirrored.", r.unresolved],
    ["oldest_group_timestamp_seconds", "When the oldest group not mirrored was committed; 0 for none.", seconds(r.oldestGroup)],
    ["differences", "Documents that differ.", r.total],
    ["last_run_timestamp_seconds", "When the last check finished.", seconds(r.finishedAt)],
    ["last_complete_timestamp_seconds", "When a check last compared everything; 0 for never.", seconds(r.lastCompleteAt)],
  ];
  return gauges.map(([n, help, v]) => `# HELP firebase_cutover_${n} ${help}\n# TYPE firebase_cutover_${n} gauge\nfirebase_cutover_${n} ${v}\n`).join("");
}
