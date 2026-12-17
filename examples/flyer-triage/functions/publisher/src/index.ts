import { DataAPI, workloadToken } from "./flyerbase.js";
import { httpWebhook } from "./publisher.js";
import { server } from "./server.js";

const env = (k: string, d?: string): string => {
  const v = process.env[k] ?? d;
  if (v === undefined) throw new Error(`${k} is required`);
  return v;
};

const log = (fields: Record<string, unknown>) =>
  console.log(JSON.stringify({ function: process.env.FLYERBASE_FUNCTION ?? "flyer-publisher", ...fields }));

// FLYERBASE_TOKEN is a fixed token for local runs; in a cluster the
// function exchanges its projected service account token.
const fixed = process.env.FLYERBASE_TOKEN;
const token = fixed
  ? async () => fixed
  : workloadToken(env("FLYERBASE_AUTH_URL"), env("FLYERBASE_SA_TOKEN_FILE", "/var/run/secrets/flyerbase/token"));

const webhook = process.env.PUBLISH_WEBHOOK_URL ? httpWebhook(process.env.PUBLISH_WEBHOOK_URL) : undefined;
const data = new DataAPI(env("FLYERBASE_DATA_URL"), token);
server({ data, webhook, log }).listen(Number(process.env.PORT ?? 8080));
