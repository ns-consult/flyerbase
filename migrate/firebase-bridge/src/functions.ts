// The forward bridge as 2nd gen Cloud Functions. Import it from
// "@flyerbase/firebase-bridge/functions" in the functions codebase; see
// examples/index.ts.

import { logger } from "firebase-functions";
import { onDocumentWrittenWithAuthContext, type DocumentOptions } from "firebase-functions/v2/firestore";
import { onObjectDeleted, onObjectFinalized, onObjectMetadataUpdated, type StorageEvent, type StorageOptions } from "firebase-functions/v2/storage";
import { mirroring } from "./endpoint.js";
import { changeFromEvent, type WrittenEventLike } from "./firestore.js";
import { applyGroup, type GroupOptions, type GroupSource } from "./groups.js";
import type { StorageMirror, StorageOutcome } from "./storage.js";
import { GroupError, ledgerCollection, type Change, type Mirror, type Outcome } from "./mirror.js";

export interface MirrorDocumentsOptions {
  /** The mirror to apply changes with; build it once per instance. */
  mirror: Mirror | (() => Mirror);
  /** Extra trigger options (region, database, retry and so on). */
  trigger?: Omit<DocumentOptions<string>, "document">;
  /**
   * Mirror the documents of one Firestore transaction together: with a
   * group source (firestoreGroupSource), a change named in a _mirror_txn
   * manifest is applied in one Flyerbase transaction with the rest of its
   * group. Without one, each document is applied on its own.
   */
  groups?: GroupSource | (() => GroupSource);
  /** Which other members of a group to mirror with a change; default all. */
  include?: GroupOptions["include"];
  /** With groups: never let a reader see part of a transaction, whatever order triggers come in; see GroupOptions.strict. */
  strictGroups?: boolean;
  /**
   * Collections whose documents, and everything below them, are not mirrored,
   * such as "sessions" or "users/{id}/drafts". Other members of a group from
   * there are left out too. The bridge's own collections always are.
   */
  exclude?: string[];
}

/** How long after its commit a change was mirrored, for a metric made of the log. */
const lag = (change: Change) => Math.max(0, Date.now() - new Date(change.time).getTime()) / 1000;

/** Whether a document is the bridge's own: a manifest or a record, not data. */
const bridgesOwn = (path: string) => {
  const root = path.split("/", 1)[0];
  return root === ledgerCollection || root.startsWith(`${ledgerCollection}_`);
};

const isWildcard = (segment: string) => /^\{[A-Za-z0-9_]+\}$/.test(segment);

/** The segments of a collection's path, such as posts/{post}/comments. */
function collectionPath(path: string): string[] {
  const s = path.split("/");
  const ok = s.length % 2 === 1 && s.every((x, i) => (i % 2 === 1 ? isWildcard(x) || !/[{}*]/.test(x) : !/[{}*]/.test(x)) && x !== "");
  if (!ok) throw new Error(`${JSON.stringify(path)} is not a collection's path, such as "posts" or "posts/{post}/comments"`);
  return s;
}

/** Whether a document's path is in one of the collections, or somewhere below. */
function isIn(collections: string[]): (path: string) => boolean {
  const all = collections.map(collectionPath);
  return (path) => {
    const s = path.split("/");
    return all.some((c) => s.length > c.length && c.every((x, i) => isWildcard(x) || x === s[i]));
  };
}

/**
 * mirrorDocuments returns a trigger that mirrors every write to documents
 * matching pattern (e.g. "posts/{id}") into Flyerbase. A failure throws, so
 * enable retries on the function: the mirror rule makes redelivery safe.
 */
export function mirrorDocuments(pattern: string, opts: MirrorDocumentsOptions) {
  let mirror: Mirror | undefined;
  let groups: GroupSource | undefined;
  const excluded = isIn(opts.exclude ?? []);
  const include = (path: string) => !excluded(path) && (opts.include?.(path) ?? true);
  const get = () => (mirror ??= typeof opts.mirror === "function" ? opts.mirror() : opts.mirror);
  const getGroups = () => (groups ??= typeof opts.groups === "function" ? opts.groups() : opts.groups);
  return mirroring(onDocumentWrittenWithAuthContext({ retry: true, ...opts.trigger, document: pattern }, async (event): Promise<Outcome | "excluded"> => {
    if (bridgesOwn(event.document) || excluded(event.document)) return "excluded";
    const change = changeFromEvent(event as unknown as WrittenEventLike);
    const source = getGroups();
    if (!source) {
      const { outcome, version } = await get().apply(change);
      logger.info("mirrored", { path: change.path, outcome, version, origin: change.origin, lagSeconds: lag(change) });
      return outcome;
    }
    try {
      const { group, results } = await applyGroup(source, get(), change, { include, strict: opts.strictGroups });
      logger.info("mirrored", {
        path: change.path, outcome: results[0].outcome, version: results[0].version, origin: change.origin, lagSeconds: lag(change),
        ...(group ? { group: group.id, members: results.length, size: group.paths.length } : {}),
      });
      return results[0].outcome;
    } catch (e) {
      if (!(e instanceof GroupError)) throw e;
      // Delivering it again can't help, and the group is on record for replayGroup.
      logger.error("group not mirrored", { path: change.path, reason: e.reason, group: e.group, members: e.paths.length, error: e.message });
      return "blocked";
    }
  }));
}

/**
 * mirrorCollections returns one trigger for each collection in the list, such as
 * ["posts", "posts/{post}/comments"], to export as one group:
 *
 *   export const mirror = mirrorCollections(collections, { mirror });
 *
 * Firebase names the functions mirror-posts and mirror-posts_comments. Each can
 * be deployed, watched and scaled by itself. exclude leaves collections out
 * everywhere.
 */
export function mirrorCollections(collections: string[], opts: MirrorDocumentsOptions): Record<string, ReturnType<typeof mirrorDocuments>> {
  const names = new Map<string, string>();
  const out: Record<string, ReturnType<typeof mirrorDocuments>> = {};
  for (const path of collections) {
    const segments = collectionPath(path);
    if (bridgesOwn(path)) throw new Error(`${path} is the bridge's own collection and is never mirrored`);
    const name = segments.filter((_, i) => i % 2 === 0).join("_").replace(/[^A-Za-z0-9_]/g, "_");
    // Cloud Run doesn't tell a from A, or _ from -.
    const other = names.get(name.toLowerCase());
    if (other !== undefined) throw new Error(`${other} and ${path} would both be the function ${name}: give one its own export with mirrorDocuments`);
    if (name.length > 48) throw new Error(`the function's name for ${path} would be longer than Firebase takes: give it its own export with mirrorDocuments`);
    names.set(name.toLowerCase(), path);
    out[name] = mirrorDocuments(`${path}/{id_}`, opts);
  }
  if (names.size === 0) throw new Error("mirrorCollections got no collections");
  return out;
}

/**
 * mirrorDatabase returns one trigger for every document of the database, at any
 * depth, but for those that exclude names. A new collection is mirrored without a
 * deployment. Every write of the database starts it, also one that is excluded.
 */
export function mirrorDatabase(opts: MirrorDocumentsOptions) {
  return mirrorDocuments("{document=**}", opts);
}

export interface MirrorObjectsOptions {
  /** The storage mirror; build it once per instance. */
  mirror: StorageMirror | (() => StorageMirror);
  /** The Firebase bucket to watch; default the project's default bucket. */
  bucket?: string;
  /** Extra trigger options (region, retry and so on). */
  trigger?: Omit<StorageOptions, "bucket">;
}

/**
 * mirrorObjects returns the triggers for uploads and for deletes that mirror a
 * Firebase bucket into Flyerbase, and one for edits of the metadata alone.
 * Export the first two, and the third if the mirror has the option metadata.
 * Each reconciles the object's current state, so they may arrive in any order.
 */
export function mirrorObjects(opts: MirrorObjectsOptions) {
  let mirror: StorageMirror | undefined;
  const get = () => (mirror ??= typeof opts.mirror === "function" ? opts.mirror() : opts.mirror);
  const options: StorageOptions = { retry: true, ...opts.trigger, ...(opts.bucket ? { bucket: opts.bucket } : {}) };
  const handler = async (event: StorageEvent): Promise<StorageOutcome> => {
    const name = event.data.name;
    const outcome = await get().sync(name, event.type);
    logger.info("mirrored object", { name, outcome, generation: event.data.generation });
    return outcome;
  };
  return {
    finalized: mirroring(onObjectFinalized(options, handler)),
    deleted: mirroring(onObjectDeleted(options, handler)),
    metadataUpdated: mirroring(onObjectMetadataUpdated(options, handler)),
  };
}
