// The forward bridge as 2nd gen Cloud Functions. Import it from
// "@flyerbase/firebase-bridge/functions" in the functions codebase; see
// examples/index.ts.

import { logger } from "firebase-functions";
import { onDocumentWrittenWithAuthContext, type DocumentOptions } from "firebase-functions/v2/firestore";
import { onObjectDeleted, onObjectFinalized, onObjectMetadataUpdated, type StorageEvent, type StorageOptions } from "firebase-functions/v2/storage";
import { changeFromEvent, type WrittenEventLike } from "./firestore.js";
import { applyGroup, groupCollection, type GroupOptions, type GroupSource } from "./groups.js";
import type { StorageMirror, StorageOutcome } from "./storage.js";
import { GroupError, type Mirror, type Outcome } from "./mirror.js";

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
}

/**
 * mirrorDocuments returns a trigger that mirrors every write to documents
 * matching pattern (e.g. "posts/{id}") into Flyerbase. A failure throws, so
 * enable retries on the function: the mirror rule makes redelivery safe.
 */
export function mirrorDocuments(pattern: string, opts: MirrorDocumentsOptions) {
  let mirror: Mirror | undefined;
  let groups: GroupSource | undefined;
  const get = () => (mirror ??= typeof opts.mirror === "function" ? opts.mirror() : opts.mirror);
  const getGroups = () => (groups ??= typeof opts.groups === "function" ? opts.groups() : opts.groups);
  return onDocumentWrittenWithAuthContext({ retry: true, ...opts.trigger, document: pattern }, async (event): Promise<Outcome> => {
    const change = changeFromEvent(event as unknown as WrittenEventLike);
    if (change.path.startsWith(`${groupCollection}/`)) return "echo"; // a manifest, not data
    const source = getGroups();
    if (!source) {
      const { outcome, version } = await get().apply(change);
      logger.info("mirrored", { path: change.path, outcome, version, origin: change.origin });
      return outcome;
    }
    try {
      const { group, results } = await applyGroup(source, get(), change, { include: opts.include, strict: opts.strictGroups });
      logger.info("mirrored", {
        path: change.path, outcome: results[0].outcome, version: results[0].version, origin: change.origin,
        ...(group ? { group: group.id, members: results.length, size: group.paths.length } : {}),
      });
      return results[0].outcome;
    } catch (e) {
      if (!(e instanceof GroupError)) throw e;
      // Delivering it again can't help, and the group is on record for replayGroup.
      logger.error("group not mirrored", { path: change.path, reason: e.reason, group: e.group, members: e.paths.length, error: e.message });
      return "blocked";
    }
  });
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
  return { finalized: onObjectFinalized(options, handler), deleted: onObjectDeleted(options, handler), metadataUpdated: onObjectMetadataUpdated(options, handler) };
}
