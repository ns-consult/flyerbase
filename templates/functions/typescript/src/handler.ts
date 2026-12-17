// A Flyerbase event function in TypeScript. Replace handle with your logic.
// See docs/functions.md.
import type { CloudEvent } from "cloudevents";

/** The data of dev.flyerbase.document.v1.* events. */
export interface DocumentData {
  old?: Record<string, unknown>;
  new?: Record<string, unknown>;
  updateMask?: string[];
}

/** Throw to dead-letter the event (HTTP 400). Any other error retries. */
export class Rejected extends Error {}

export function log(fields: Record<string, unknown>): void {
  console.log(JSON.stringify({
    project: process.env.FLYERBASE_PROJECT, env: process.env.FLYERBASE_ENV,
    function: process.env.FLYERBASE_FUNCTION, ...fields,
  }));
}

/**
 * Runs once per delivery. Delivery is at least once, so make it safe to
 * repeat for the same event id.
 */
export async function handle(event: CloudEvent<DocumentData>): Promise<void> {
  if (typeof event.data !== "object" || event.data === null) {
    throw new Rejected("expected JSON object data");
  }
  log({
    msg: "event", id: event.id, type: event.type, subject: event.subject,
    by: event.authid, hops: event.hops, new: event.data.new,
  });
}
