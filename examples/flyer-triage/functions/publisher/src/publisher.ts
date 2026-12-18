// The flyer triage publisher: plain code, not an agent. It publishes an
// event document once the checker passed it (status "ok"), or, for one the
// checker flagged, once a person granted an approval for it. See
// ../../README.md.
import type { CloudEvent } from "cloudevents";
import { causeOf, DataAPI, HTTPError, type Write } from "./flyerbase.js";

const prefix = "dev.flyerbase.";
export const DocumentUpdated = prefix + "document.v1.updated";
export const ApprovalGranted = prefix + "approval.v1.granted";

/** The data of document.v1.* and approval.v1.* events. */
export interface DocumentData {
  old?: Record<string, unknown>;
  new?: Record<string, unknown>;
  updateMask?: string[];
}

/** Throw to dead-letter the event (HTTP 400). Any other error retries. */
export class Rejected extends Error {}

/** Posts a published event somewhere outside, such as a website or chat. */
export type Webhook = (doc: { id: string; event: Record<string, unknown>; publishedAt: string }, key: string) => Promise<void>;

export interface Deps {
  data: DataAPI;
  webhook?: Webhook;
  log?: (fields: Record<string, unknown>) => void;
}

export type Outcome = "published" | "already-published" | "skipped";

/**
 * Handles one delivery. Delivery is at least once, so this is idempotent:
 * an event already published is left alone, and publishedAt is the time of
 * the triggering event, not of the delivery, so a retry writes the same
 * values. The webhook gets the trigger id as its idempotency key.
 *
 * With dryRun (a rollout mirroring the event to a candidate revision), reads
 * still happen but the write is appended to dryRun and the webhook is not
 * called.
 */
export async function handle(event: CloudEvent<DocumentData>, deps: Deps, dryRun?: Write[]): Promise<Outcome> {
  const log = deps.log ?? (() => {});
  if (typeof event.data !== "object" || event.data === null) {
    throw new Rejected("expected JSON object data");
  }
  let id: string;
  let doc: Record<string, unknown>;
  switch (event.type) {
    case DocumentUpdated: {
      id = docID(event.subject, "events");
      doc = event.data.new ?? {};
      if (doc.status !== "ok") return "skipped";
      break;
    }
    case ApprovalGranted: {
      const approval = event.data.new ?? {};
      if (approval.decision !== "granted" || typeof approval.event !== "string" || approval.event === "") {
        throw new Rejected("approval without a granted decision and an event id");
      }
      if (!event.approvalid) throw new Rejected("approval event without approvalid");
      id = approval.event;
      // Read the event as it is now: the approval names it, it doesn't carry it.
      const current = await deps.data.get<Record<string, unknown>>(`events/${id}`);
      if (!current) throw new Rejected(`approval for missing event ${id}`);
      doc = current.data;
      if (doc.status !== "flagged") return "skipped";
      break;
    }
    default:
      // Other events on the same subjects, such as approval.v1.denied.
      return "skipped";
  }
  if (doc.published === true) {
    log({ msg: "already published", event: id, trigger: event.id });
    return "already-published";
  }
  const publishedAt = event.time ?? new Date().toISOString();
  if (dryRun) {
    dryRun.push({ method: "PATCH", path: `events/${id}`, updateMask: "published,publishedAt", body: { published: true, publishedAt } });
    log({ msg: "would publish (dry run)", event: id, trigger: event.id });
    return "published";
  }
  try {
    await deps.data.update(`events/${id}`, { published: true, publishedAt }, causeOf(event));
  } catch (err) {
    // 403 is the rules saying no: retrying won't change that.
    if (err instanceof HTTPError && err.status === 403) throw new Rejected(err.message);
    throw err;
  }
  if (deps.webhook) await deps.webhook({ id, event: doc, publishedAt }, event.id);
  log({ msg: "published", event: id, trigger: event.id, approval: event.approvalid });
  return "published";
}

/** The document id from a subject like documents/events/e1. */
function docID(subject: string | undefined, collection: string): string {
  const parts = (subject ?? "").split("/");
  if (parts.length !== 3 || parts[0] !== "documents" || parts[1] !== collection || parts[2] === "") {
    throw new Rejected(`subject ${subject} is not a document in ${collection}`);
  }
  return parts[2];
}

/** A webhook that POSTs JSON with an Idempotency-Key header. */
export function httpWebhook(url: string, f: typeof fetch = fetch): Webhook {
  return async (body, key) => {
    const res = await f(url, {
      method: "POST",
      headers: { "content-type": "application/json", "idempotency-key": key },
      body: JSON.stringify(body),
    });
    if (!res.ok) throw new Error(`webhook: ${res.status}`);
  };
}
