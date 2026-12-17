// A TypeScript event function: node:http plus the CloudEvents SDK.
// It knows nothing about NATS, Knative or the dispatcher.
import { createServer } from "node:http";
import { HTTP, CloudEvent } from "cloudevents";

const attempts = new Map<string, number>();

createServer((req, res) => {
  const chunks: Buffer[] = [];
  req.on("data", (c: Buffer) => chunks.push(c));
  req.on("end", () => {
    let ev: CloudEvent<{ new?: { mode?: string } }>;
    try {
      ev = HTTP.toEvent({ headers: req.headers, body: Buffer.concat(chunks).toString() }) as CloudEvent<{ new?: { mode?: string } }>;
    } catch (e) {
      res.writeHead(400).end(String(e));
      return;
    }
    const mode = ev.data?.new?.mode ?? "ok";
    const n = (attempts.get(ev.id) ?? 0) + 1;
    attempts.set(ev.id, n);
    let status = 200;
    if (mode === "5xx") status = 500;
    else if (mode === "4xx") status = 422;
    else if (mode === "flaky" && n <= 2) status = 503;
    const finish = () => {
      console.log(JSON.stringify({
        fn: "node", svc: process.env.K_SERVICE, id: ev.id, type: ev.type, subject: ev.subject,
        lat_ms: Date.now() - Date.parse(ev.time ?? ""), status, seen: n,
      }));
      res.writeHead(status).end();
    };
    if (mode === "slow") setTimeout(finish, 2000);
    else finish();
  });
}).listen(Number(process.env.PORT ?? 8080));
