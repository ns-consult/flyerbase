// The reverse bridge as a Flyerbase Function: an HTTP server that takes
// binary-mode CloudEvents from the dispatcher (docs/functions.md).
// 204 when handled, 400 for an event it can never handle (not retried),
// 500 otherwise, so the dispatcher redelivers; the rule makes a redelivery
// a duplicate.

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { DocumentEvent, ReverseBridge } from "./reverse.js";
import type { Outcome } from "./mirror.js";

const header = (h: IncomingHttpHeaders, k: string) => {
  const v = h[k];
  return Array.isArray(v) ? v[0] : v;
};

/** eventFromHTTP reads a binary-mode CloudEvent's attributes and JSON body. */
export function eventFromHTTP(headers: IncomingHttpHeaders, body: string): DocumentEvent {
  const type = header(headers, "ce-type");
  const subject = header(headers, "ce-subject");
  const time = header(headers, "ce-time");
  if (!type || !subject || !time) throw new Error("ce-type, ce-subject and ce-time are required");
  return {
    type,
    subject,
    time,
    sequence: header(headers, "ce-sequence"),
    authtype: header(headers, "ce-authtype"),
    authid: header(headers, "ce-authid"),
    data: body ? JSON.parse(body) : undefined,
  };
}

export interface ReverseServerOptions {
  /** Called once per event, for logs and metrics. */
  onOutcome?: (e: DocumentEvent, outcome: Outcome | "failed", err?: unknown) => void;
}

export function reverseServer(bridge: ReverseBridge, opts: ReverseServerOptions = {}): Server {
  return createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      let e: DocumentEvent;
      try {
        e = eventFromHTTP(req.headers, Buffer.concat(chunks).toString());
        if (!e.type.includes("document.v1.") || !e.subject.startsWith("documents/")) throw new Error(`not a document event: ${e.type}`);
      } catch (err) {
        res.writeHead(400, { "content-type": "text/plain" }).end(String(err));
        return;
      }
      try {
        const outcome = await bridge.handle(e);
        opts.onOutcome?.(e, outcome);
        res.writeHead(204).end();
      } catch (err) {
        opts.onOutcome?.(e, "failed", err);
        res.writeHead(500, { "content-type": "text/plain" }).end(String(err));
      }
    });
  });
}
