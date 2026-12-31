// The HTTP side: turns a binary-mode CloudEvent into a call to handle and
// the result into a status code the dispatcher understands. A dry run that
// succeeds is answered with a dev.flyerbase.function.v1.dryrun event that
// lists the writes handle would have made.
import { createServer, type Server } from "node:http";
import { HTTP, type CloudEvent } from "cloudevents";
import { causeOf, Data, DataAPI, DRY_RUN_TYPE, isDryRun } from "./flyerbase.js";
import { handle as defaultHandle, Rejected, type DocumentData } from "./handler.js";
import { log, withTrace } from "./log.js";

export type Handler = (event: CloudEvent<DocumentData>, db: Data) => Promise<void>;

export function server(api: DataAPI | undefined = DataAPI.fromEnv(), handle: Handler = defaultHandle): Server {
  return createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      let event: CloudEvent<DocumentData>;
      try {
        event = HTTP.toEvent({ headers: req.headers, body: Buffer.concat(chunks).toString() }) as CloudEvent<DocumentData>;
      } catch (err) {
        log({ severity: "ERROR", message: "malformed", err: String(err) });
        res.writeHead(400).end();
        return;
      }
      const db = new Data(api, causeOf(event), isDryRun(event));
      try {
        await withTrace(event.traceparent, () => handle(event, db));
      } catch (err) {
        const rejected = err instanceof Rejected;
        await withTrace(event.traceparent, async () =>
          log({ severity: "ERROR", message: rejected ? "rejected" : "failed", err: String(err) }));
        res.writeHead(rejected ? 400 : 500).end();
        return;
      }
      if (!db.dryRun) {
        res.writeHead(204).end();
        return;
      }
      res.writeHead(200, {
        "ce-specversion": "1.0", "ce-id": event.id, "ce-source": event.source, "ce-type": DRY_RUN_TYPE,
        ...(event.subject ? { "ce-subject": event.subject } : {}),
        "content-type": "application/json",
      }).end(JSON.stringify({ writes: db.writes, ...(db.calls.length ? { calls: db.calls } : {}) }));
    });
  });
}

