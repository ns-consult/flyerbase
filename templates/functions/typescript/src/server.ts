// The HTTP side: turns a binary-mode CloudEvent into a call to handle and
// the result into a status code the dispatcher understands.
import { createServer, type Server } from "node:http";
import { HTTP, type CloudEvent } from "cloudevents";
import { handle, log, Rejected, type DocumentData } from "./handler.js";

export function server(): Server {
  return createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      let event: CloudEvent<DocumentData>;
      try {
        event = HTTP.toEvent({ headers: req.headers, body: Buffer.concat(chunks).toString() }) as CloudEvent<DocumentData>;
      } catch (err) {
        log({ msg: "malformed", err: String(err) });
        res.writeHead(400).end();
        return;
      }
      try {
        await handle(event);
        res.writeHead(204).end();
      } catch (err) {
        const rejected = err instanceof Rejected;
        log({ msg: rejected ? "rejected" : "failed", err: String(err) });
        res.writeHead(rejected ? 400 : 500).end();
      }
    });
  });
}
