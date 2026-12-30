// What server.sh needs around the services: the issuer of service account
// tokens that a cluster would be, with the token file it keeps fresh, and TLS
// on one host in front of the endpoint (gRPC over HTTP/2, the rest over 1.1)
// and the Auth API (/auth/), as the gateway's routes have them.
import { createServer, request } from "node:http";
import { createServer as createTLS } from "node:tls";
import { connect } from "node:net";
import { readFileSync, renameSync, writeFileSync } from "node:fs";
import { generateKeyPairSync, sign } from "node:crypto";

const { CLUSTER_PORT, TLS_PORT, TLS_DIR, SUBJECT_TOKEN, AUTH_PORT, GRPC_PORT, HTTP_PORT } = process.env;

const { publicKey, privateKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
const issuer = `http://127.0.0.1:${CLUSTER_PORT}`;
const b64 = (o) => Buffer.from(typeof o === "string" ? o : JSON.stringify(o)).toString("base64url");
function issue() {
  const now = Math.floor(Date.now() / 1000);
  const body = `${b64({ alg: "ES256", kid: "k1", typ: "JWT" })}.${b64({ iss: issuer, aud: ["flyerbase-auth"], sub: "system:serviceaccount:shop:server", iat: now, exp: now + 60 })}`;
  const sig = sign("sha256", Buffer.from(body), { key: privateKey, dsaEncoding: "ieee-p1363" }).toString("base64url");
  writeFileSync(`${SUBJECT_TOKEN}.new`, `${body}.${sig}`);
  renameSync(`${SUBJECT_TOKEN}.new`, SUBJECT_TOKEN);
}
issue();
setInterval(issue, 10_000);
createServer((_, res) => {
  res.setHeader("Content-Type", "application/json");
  res.end(JSON.stringify({ keys: [{ ...publicKey.export({ format: "jwk" }), kid: "k1", use: "sig", alg: "ES256" }] }));
}).listen(CLUSTER_PORT, "127.0.0.1");

const web = createServer((req, res) => {
  const [port, path] = req.url.startsWith("/auth/") ? [AUTH_PORT, req.url.slice("/auth".length)] : [HTTP_PORT, req.url];
  const up = request({ host: "127.0.0.1", port, method: req.method, path, headers: req.headers }, (r) => {
    res.writeHead(r.statusCode, r.headers);
    r.pipe(res);
  });
  up.on("error", () => res.headersSent ? res.destroy() : res.writeHead(502).end());
  res.on("close", () => up.destroy());
  req.pipe(up);
});
createTLS({ key: readFileSync(`${TLS_DIR}/tls.key`), cert: readFileSync(`${TLS_DIR}/tls.crt`), ALPNProtocols: ["http/1.1", "h2"] }, (socket) => {
  if (socket.alpnProtocol !== "h2") return web.emit("connection", socket);
  const up = connect(Number(GRPC_PORT), "127.0.0.1");
  for (const s of [socket, up]) s.setNoDelay(true).on("error", () => { socket.destroy(); up.destroy(); });
  socket.pipe(up).pipe(socket);
}).listen(TLS_PORT, "127.0.0.1");
