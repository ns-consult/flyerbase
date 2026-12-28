// The records that the mirror keeps of where its writes came from.

import { createHash } from "node:crypto";
import type { Data } from "@flyerbase/web";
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
  /**
   * What the write did, if the mirror keeps a feed and the write is within it
   * (see FeedOptions); the fields below are there only then.
   */
  type?: "created" | "updated" | "deleted";
  /** The document after the write; none for a delete. */
  after?: Data;
  /** The document before it; none for a create, or if it was too large to keep. */
  before?: Data;
  /** The commit time of the write that before is from, and the key of its record. */
  beforeTime?: string;
  beforeKey?: string;
  /** Made by the reverse bridge: the change happened on Flyerbase, where it has an event of its own. */
  echo?: boolean;
}

/** A feed of every Firestore write, one record each; see MirrorOptions.origins. */
export interface FeedOptions {
  /**
   * Where coverage begins: writes committed from here on (RFC 3339) are kept
   * with their values. Set it to a time when the triggers were already
   * running, and don't change it afterwards.
   */
  since: string | Date;
}

/** Where a mirror's changes come from, and what it keeps of them. */
export interface OriginOptions {
  /** Names the Firestore database, such as "projects/acme/databases/(default)". */
  source: string;
  feed?: FeedOptions;
}

/**
 * sourceKey names one write: the same whichever trigger brought it, how often
 * and in what order. A document has at most one write at a commit time.
 */
export function sourceKey(source: string, path: string, time: string): string {
  return createHash("sha256").update(`${source}\n${path}\n${time}`).digest("hex").slice(0, 32);
}
