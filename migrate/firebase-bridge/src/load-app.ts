// Loads the module of a Firebase app the way that Cloud Functions does.

import { existsSync, readFileSync, statSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { parseEnv } from "node:util";
import { useFlyerbaseFirestore } from "./app-firestore.js";
import { configWithBucket } from "./firebase-config.js";
import { settleParams } from "./params.js";

/** The file of an app's module, given that or the folder of its package. */
export function moduleFile(path: string): string {
  return createRequire(import.meta.url).resolve(resolve(path));
}

/** Loads the app. Functions for files that name no bucket don't stop it. */
export async function loadApp(file: string): Promise<Record<string, unknown>> {
  process.env.GCLOUD_PROJECT ||= process.env.GOOGLE_CLOUD_PROJECT || process.env.FLYERBASE_PROJECT || "";
  if (!process.env.GCLOUD_PROJECT) delete process.env.GCLOUD_PROJECT;
  useFlyerbaseFirestore(file);
  const before = process.env.FIREBASE_CONFIG;
  const config = configWithBucket(process.env);
  if (config) process.env.FIREBASE_CONFIG = config;
  try {
    const app = (await import(pathToFileURL(file).href)) as Record<string, unknown>;
    settleParams(file);
    return app;
  } finally {
    if (before !== undefined) process.env.FIREBASE_CONFIG = before;
    else delete process.env.FIREBASE_CONFIG;
  }
}

/**
 * The variables in the .env files of a codebase, as the Firebase CLI takes them:
 * .env for every environment, then .env.{environment}, whose values win.
 */
export function envFiles(path: string, environment?: string): Record<string, string> {
  let dir = resolve(path);
  if (!statSync(dir).isDirectory()) dir = dirname(dir);
  while (!existsSync(join(dir, "package.json")) && dirname(dir) !== dir) dir = dirname(dir);
  const out: Record<string, string> = {};
  for (const name of [".env", ...(environment ? [`.env.${environment}`] : [])]) {
    const file = join(dir, name);
    if (existsSync(file)) Object.assign(out, parseEnv(readFileSync(file, "utf8")));
  }
  return out;
}
