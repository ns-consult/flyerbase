// What firebase-functions notes on a function about how it is triggered
// (__endpoint), in one form for functions of both generations: the names of the
// 2nd generation's events, filters and options.

import { configOfProject, configWithBucket } from "./firebase-config.js";

export interface Endpoint {
  platform?: string;
  eventTrigger?: { eventType: string; eventFilters?: Record<string, unknown>; eventFilterPathPatterns?: Record<string, unknown>; retry?: unknown };
  scheduleTrigger?: Record<string, unknown>;
  blockingTrigger?: { eventType: string; options?: Record<string, unknown> };
  [key: string]: unknown;
}

/** The 1st generation's events that have one in the 2nd. */
const secondNames: Record<string, string> = {
  "providers/cloud.firestore/eventTypes/document.create": "google.cloud.firestore.document.v1.created",
  "providers/cloud.firestore/eventTypes/document.update": "google.cloud.firestore.document.v1.updated",
  "providers/cloud.firestore/eventTypes/document.delete": "google.cloud.firestore.document.v1.deleted",
  "providers/cloud.firestore/eventTypes/document.write": "google.cloud.firestore.document.v1.written",
  "google.storage.object.finalize": "google.cloud.storage.object.v1.finalized",
  "google.storage.object.delete": "google.cloud.storage.object.v1.deleted",
  "google.storage.object.archive": "google.cloud.storage.object.v1.archived",
  "google.storage.object.metadataUpdate": "google.cloud.storage.object.v1.metadataUpdated",
  "providers/firebase.auth/eventTypes/user.create": "google.firebase.auth.user.v2.created",
  "providers/firebase.auth/eventTypes/user.delete": "google.firebase.auth.user.v2.deleted",
  "google.pubsub.topic.publish": "google.cloud.pubsub.topic.v1.messagePublished",
};

const mirrors = Symbol.for("flyerbase.dev/mirrors"); // an app may have a copy of the kit of its own

/** Notes on a function that it copies out of Firebase, so that it is never run on Flyerbase, where it would copy onto itself. */
export function mirroring<F extends object>(fn: F): F {
  return Object.defineProperty(fn, mirrors, { value: true });
}

/** Whether the function is one of the kit's own that copy out of Firebase. */
export const isMirroring = (fn: unknown): boolean => typeof fn === "function" && mirrors in fn;

/** Whether the function is of the 1st generation (firebase-functions/v1). */
export const isFirstGen = (endpoint: Endpoint | undefined): boolean => endpoint?.platform === "gcfv1";

/** The endpoint of a function made with firebase-functions, or undefined if it isn't one. */
export function endpointOf(fn: unknown): Endpoint | undefined {
  if (typeof fn !== "function") return undefined;
  const endpoint = read(fn as { __endpoint?: Endpoint });
  return endpoint && isFirstGen(endpoint) ? second(endpoint) : endpoint;
}

/** A 1st gen function works its endpoint out when it is read, and then asks for a project and the default bucket. */
function read(fn: { __endpoint?: Endpoint }): Endpoint | undefined {
  const { GCLOUD_PROJECT: project, FIREBASE_CONFIG: config } = process.env;
  const withBucket = configWithBucket(process.env) ?? (project && !config ? configOfProject(project) : undefined);
  if (withBucket) process.env.FIREBASE_CONFIG = withBucket;
  process.env.GCLOUD_PROJECT ||= "flyerbase";
  try {
    return fn.__endpoint;
  } finally {
    if (project === undefined) delete process.env.GCLOUD_PROJECT;
    if (config === undefined) delete process.env.FIREBASE_CONFIG;
    else process.env.FIREBASE_CONFIG = config;
  }
}

function second(first: Endpoint): Endpoint {
  const out = { ...first };
  const { eventTrigger: event, scheduleTrigger: schedule } = first;
  if (event && Object.hasOwn(secondNames, event.eventType)) {
    out.eventTrigger = { ...event, eventType: secondNames[event.eventType], eventFilters: filters(filled(String(event.eventFilters?.resource))) };
  }
  if (schedule) {
    const { retryConfig, ...rest } = schedule as { retryConfig?: Record<string, unknown> };
    const retry: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(retryConfig ?? {})) {
      // "5s" in the 1st generation, 5 in the 2nd.
      if (typeof v === "string" && k.endsWith("Duration")) retry[k.replace(/Duration$/, "Seconds")] = Number(filled(v).replace(/s$/, ""));
      else retry[k] = v;
    }
    out.scheduleTrigger = Object.fromEntries(Object.entries({ ...rest, retryConfig: retry }).map(([k, v]) => [k, typeof v === "string" ? filled(v) : v]));
  }
  return out;
}

/** What a 1st gen resource name says. */
function filters(resource: string): Record<string, unknown> {
  const document = /^projects\/[^/]+\/databases\/([^/]+)\/documents(?:@([^/]*))?\/(.+)$/s.exec(resource);
  if (document) return { database: document[1], ...(document[2] && { namespace: document[2] }), document: document[3] };
  const other = /^projects\/[^/]+\/(buckets|topics)\/(.+)$/s.exec(resource);
  return other ? { [other[1] === "buckets" ? "bucket" : "topic"]: other[2] } : { resource };
}

/** A text with the values of the parameters (defineString) in it, which the 1st generation leaves to the Firebase CLI. */
function filled(s: string): string {
  return s.replace(/\{\{(.*?)\}\}/g, (_, expression: string) => {
    const name = /^\s*params\.(\w+)\s*$/.exec(expression)?.[1];
    const value = name === undefined ? undefined : process.env[name];
    if (value === undefined) throw new Error(`the parameter${name ? ` ${name}` : `s in ${expression.trim()}`} has to have its value in the environment`);
    return value;
  });
}
