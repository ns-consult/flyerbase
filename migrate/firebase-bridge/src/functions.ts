// The forward bridge as 2nd gen Cloud Functions. Import it from
// "@flyerbase/firebase-bridge/functions" in the functions codebase; see
// examples/index.ts.

import { logger } from "firebase-functions";
import { onDocumentWrittenWithAuthContext, type DocumentOptions } from "firebase-functions/v2/firestore";
import { changeFromEvent, type WrittenEventLike } from "./firestore.js";
import type { Mirror, Outcome } from "./mirror.js";

export interface MirrorDocumentsOptions {
  /** The mirror to apply changes with; build it once per instance. */
  mirror: Mirror | (() => Mirror);
  /** Extra trigger options (region, database, retry and so on). */
  trigger?: Omit<DocumentOptions<string>, "document">;
}

/**
 * mirrorDocuments returns a trigger that mirrors every write to documents
 * matching pattern (e.g. "posts/{id}") into Flyerbase. A failure throws, so
 * enable retries on the function: the mirror rule makes redelivery safe.
 */
export function mirrorDocuments(pattern: string, opts: MirrorDocumentsOptions) {
  let mirror: Mirror | undefined;
  const get = () => (mirror ??= typeof opts.mirror === "function" ? opts.mirror() : opts.mirror);
  return onDocumentWrittenWithAuthContext({ retry: true, ...opts.trigger, document: pattern }, async (event): Promise<Outcome> => {
    const change = changeFromEvent(event as unknown as WrittenEventLike);
    const { outcome, version } = await get().apply(change);
    logger.info("mirrored", { path: change.path, outcome, version, origin: change.origin });
    return outcome;
  });
}
