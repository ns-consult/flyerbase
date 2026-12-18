// The HTTP side: turns a binary-mode CloudEvent into a call to handle and
// the result into a status code the dispatcher understands.
import { createServer, type Server } from "node:http";
import { HTTP, type CloudEvent } from "cloudevents";
import { DRY_RUN_TYPE, isDryRun, type Write } from "./flyerbase.js";
import { handle, Rejected, type DocumentData, type Deps } from "./publisher.js";

export function server(deps: Deps): Server {
  const log = deps.log ?? (() => {});
  return createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      let event: CloudEvent<DocumentData>;
      try {
        event = HTTP.toEvent({ headers: req.headers, body: Buffer.concat(chunks).toString() }) as CloudEvent<DocumentData>;
        // The dispatcher sends the delivery's trace as a plain W3C header;
        // keep it on the event so the publish joins the same trace.
        const tp = req.headers.traceparent;
        if (typeof tp === "string" && !event.traceparent) event = event.cloneWith({ traceparent: tp }, false);
      } catch (err) {
        log({ msg: "malformed", err: String(err) });
        res.writeHead(400).end();
        return;
      }
      const writes: Write[] | undefined = isDryRun(event) ? [] : undefined;
      try {
        await handle(event, deps, writes);
      } catch (err) {
        const rejected = err instanceof Rejected;
        log({ msg: rejected ? "rejected" : "failed", trigger: event.id, err: String(err) });
        res.writeHead(rejected ? 400 : 500).end();
        return;
      }
      if (!writes) {
        res.writeHead(204).end();
        return;
      }
      // A dry run answers with the writes it would have made.
      res.writeHead(200, {
        "ce-specversion": "1.0", "ce-id": event.id, "ce-source": event.source, "ce-type": DRY_RUN_TYPE,
        ...(event.subject ? { "ce-subject": event.subject } : {}),
        "content-type": "application/json",
      }).end(JSON.stringify({ writes }));
    });
  });
}
