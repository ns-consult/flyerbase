// The records that the mirror keeps of where its writes came from.

import { createHash } from "node:crypto";
import type { ChangeKind } from "./mirror.js";

/** One record for each Flyerbase transaction of the bridge that mirrored something. */
export const originCollection = "_mirror_origins";
/** One record for each Firestore write whose trigger was delivered, at sourceKey. */
export const eventCollection = "_mirror_events";

/** What a mirrored write was, in the transaction that wrote it. Never changed. */
export interface OriginMember {
  path: string;
  source: string;
  /** sourceKey of the original write. */
  key: string;
  time: string;
  kind: ChangeKind;
  /** hashData of what was written. */
  hash: string;
  /** Who made the original write, as far as the mirror knew then. */
  origin: string;
  /** The transaction group it was committed in, if known. */
  commit?: string;
  /** The time is not that of a write: the document was found gone. */
  inferred?: boolean;
}

/** Stored in originCollection in the same transaction as the writes. */
export interface OriginRecord {
  /** The highest version the transaction read, so before its writes and after the ones they replace. */
  seq: number;
  /** When it was written, normalized by normTime. */
  at: string;
  paths: string[];
  members: OriginMember[];
}

/** A Firestore write, as its own trigger told it. Never changed. */
export interface SourceEvent {
  source: string;
  path: string;
  time: string;
  eventId: string;
  origin: string;
  hash: string;
  deleted: boolean;
  commit?: string;
  /** When it was recorded, normalized by normTime. */
  at: string;
}

/**
 * sourceKey names one write: the same whichever trigger brought it, how often
 * and in what order. A document has at most one write at a commit time.
 */
export function sourceKey(source: string, path: string, time: string): string {
  return createHash("sha256").update(`${source}\n${path}\n${time}`).digest("hex").slice(0, 32);
}
