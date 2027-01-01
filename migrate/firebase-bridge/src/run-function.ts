// Runs a function made with firebase-functions on Flyerbase's events, as it
// is: a server for the dispatcher's binary-mode CloudEvents (docs/functions.md)
// that hands each to the function as the event that Firebase would send. The
// app's own firebase-functions makes the snapshots out of it, so their values
// are of the classes that the app imports.

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import { decodeData, Timestamp, type Data } from "@flyerbase/web";
import { endpointOf, isFirstGen, isMirroring, type Endpoint } from "./endpoint.js";
import { configOfProject } from "./firebase-config.js";
import { documentEventData, documentEventJSON, type EventDocument } from "./firestore-event.js";
import { RefPath } from "./firestore.js";
import { normTime } from "./mirror.js";

const documentEvent = "dev.flyerbase.document.v1.";
const scheduleFired = "dev.flyerbase.schedule.v1.fired";
const objectEvent = "dev.flyerbase.object.v1.";
const taskDispatched = "dev.flyerbase.task.v1.dispatched";
const topicPublished = "dev.flyerbase.topic.v1.published";
const firestoreEvent = "google.cloud.firestore.document.v1.";
const storageEvent = "google.cloud.storage.object.v1.";
const messagePublished = "google.cloud.pubsub.topic.v1.messagePublished";

/** The kinds of document functions, and the Flyerbase events that each takes. An erasure is a delete to every consumer (ADR-0014). */
const documentKinds: Record<string, { name: string; takes: string[] }> = {
  created: { name: "onDocumentCreated", takes: ["created"] },
  updated: { name: "onDocumentUpdated", takes: ["updated"] },
  deleted: { name: "onDocumentDeleted", takes: ["deleted", "erased"] },
  written: { name: "onDocumentWritten", takes: ["created", "updated", "deleted", "erased"] },
};

/** The event without the "WithAuthContext" of onDocumentCreatedWithAuthContext and its like, which get the same event and who caused it. */
export const withoutAuth = (eventType: string): string => (eventType.startsWith(firestoreEvent) ? eventType.replace(/\.withAuthContext$/, "") : eventType);

/**
 * Who made a change, by what Flyerbase calls them, as Firebase's authType. It
 * has no word for a person, who is "unknown" there too.
 */
const authTypes = new Map([["unauthenticated", "unauthenticated"], ["workload", "service_account"], ["agent", "service_account"], ["system", "system"]]);

/** The kinds of file functions. Flyerbase's events have the same names as Firebase's. */
const objectKinds: Record<string, string> = { finalized: "onObjectFinalized", deleted: "onObjectDeleted" };

/** The events of users, by Firebase's names in the 2nd generation, and what Flyerbase calls them. */
export const userEvents: Record<string, { v2: string; v1: string; takes: string; on: string }> = {
  "google.firebase.auth.user.v2.created": { v2: "onUserCreated", v1: "onCreate", takes: "dev.flyerbase.auth.v1.userCreated", on: "created" },
  "google.firebase.auth.user.v2.deleted": { v2: "onUserDeleted", v1: "onDelete", takes: "dev.flyerbase.auth.v1.userDeleted", on: "deleted" },
};

/** Those that Flyerbase has no events for. */
const noObjectKinds: Record<string, string> = { archived: "onObjectArchived", metadataUpdated: "onObjectMetadataUpdated" };

/** An event that the function isn't for, or that can't be read. Delivering it again can't help. */
class BadEvent extends Error {}

interface CloudEvent {
  id: string;
  type: string;
  source: string;
  subject: string;
  time: string;
  specversion: string;
  /** Who caused it: user, workload and so on, and their id. */
  authtype?: string;
  authid?: string;
  /** The trace of the write that caused it. */
  traceparent?: string;
  /** Flyerbase-Delivery-Attempt, as the dispatcher sent it. */
  deliveryAttempt: string;
  data: unknown;
}

/** A function that the server can run. */
export interface Runnable {
  /** What it is, for the log: "onDocumentCreated orders/{orderId}". */
  what: string;
  /** Reads the POST as a CloudEvent. Throws BadEvent if it isn't one. */
  read?(h: IncomingHttpHeaders, body: string): CloudEvent;
  /** Checks that the event is one for the function, and returns the call with it. Throws BadEvent if it isn't. */
  prepare(e: CloudEvent): () => Promise<void>;
}

type AnyFunction = ((...args: unknown[]) => unknown) & {
  run?: (...args: unknown[]) => unknown;
};

/** What an app's module exports under name, ready to run. Throws an error that names what is wrong with it. */
export function runnable(name: string, exported: unknown, decodes = false): Runnable {
  const fn = exported as AnyFunction;
  const endpoint = endpointOf(exported);
  if (isMirroring(exported)) throw new Error(`${name} copies from Firebase to Flyerbase, so it stays on Firebase`);
  if (endpoint?.platform === "gcfv2" || isFirstGen(endpoint)) {
    const first = isFirstGen(endpoint);
    if (endpoint!.scheduleTrigger) return first ? firstSchedule(fn) : schedule(fn);
    if (endpoint!.taskQueueTrigger) return onTask(fn, first);
    const type = endpoint!.eventTrigger?.eventType ?? "";
    const kind = type.startsWith(firestoreEvent) ? withoutAuth(type).slice(firestoreEvent.length) : "";
    if (Object.hasOwn(documentKinds, kind)) return onDocument(fn, endpoint!, kind, decodes);
    if (type === messagePublished) return onMessage(fn, first);
    if (Object.hasOwn(userEvents, type)) {
      if (endpoint!.eventTrigger?.eventFilters?.tenantid) throw new Error(`${name} is for the users of one tenant, which is not supported: Flyerbase has no tenants`);
      return onUser(fn, type, first);
    }
    const change = type.startsWith(storageEvent) ? type.slice(storageEvent.length) : "";
    if (Object.hasOwn(objectKinds, change)) return onObject(fn, change, first);
    if (Object.hasOwn(noObjectKinds, change)) {
      throw new Error(`${name} is made with ${noObjectKinds[change]}, which is not supported: Flyerbase has no such event, only those for ${Object.values(objectKinds).join(" and ")}`);
    }
  }
  throw new Error(
    `${name} is ${describe(exported)}, which is not supported: it has to be made with ` +
      `${Object.values(documentKinds).map((k) => k.name).join(", ")} of firebase-functions/v2/firestore, with ${Object.values(objectKinds).join(" or ")} of firebase-functions/v2/storage, with onSchedule of firebase-functions/v2/scheduler, with onTaskDispatched of firebase-functions/v2/tasks, with onMessagePublished of firebase-functions/v2/pubsub, with beforeUserCreated, beforeUserSignedIn, onUserCreated or onUserDeleted of firebase-functions/v2/identity, or with onCall of firebase-functions/v2/https, or with their like in firebase-functions/v1`,
  );
}

function describe(exported: unknown): string {
  if (typeof exported !== "function") return exported === null ? "null" : `of type ${typeof exported}`;
  const endpoint = endpointOf(exported);
  if (!endpoint) return "a plain function";
  const trigger = endpoint.eventTrigger?.eventType ?? Object.keys(endpoint).find((k) => k.endsWith("Trigger")) ?? "unknown";
  return `a ${endpoint.platform === "gcfv1" ? "1st gen " : ""}Firebase function with the trigger ${trigger}`;
}

/**
 * Whether the app's firebase-functions decodes %-escapes in the parameters it
 * takes from a document's path, as the versions from 7 do.
 */
export async function decodesParams(require: (id: string) => unknown): Promise<boolean> {
  let id: string | undefined;
  try {
    const { onDocumentCreated } = require("firebase-functions/v2/firestore") as { onDocumentCreated(path: string, f: (e: { params: { id: string } }) => void): AnyFunction };
    await onDocumentCreated("a/{id}", (e) => void (id = e.params.id))({ id: "", type: `${firestoreEvent}created`, document: "a/%25" });
  } catch {
    // The app finds firebase-functions in another way, or not at all.
  }
  return id === "%";
}

function onDocument(fn: AnyFunction, endpoint: Endpoint, kind: string, decodes: boolean): Runnable {
  const { name, takes } = documentKinds[kind];
  const trigger = endpoint.eventTrigger!;
  const declared = trigger.eventFilterPathPatterns?.document ?? trigger.eventFilters?.document;
  // A path can be a parameter of the app (defineString), which has its value once the app is loaded.
  const given = typeof declared === "string" ? declared : (declared as { value?(): unknown } | undefined)?.value?.();
  if (typeof given !== "string" || !given) throw new Error(`the ${name} function has no document path. A parameter that it comes from has to be in the environment`);
  const pattern = given.replace(/^\/+|\/+$/g, "");
  const fits = pathMatcher(pattern);
  return {
    what: `${name} ${pattern}`,
    prepare(e) {
      const change = e.type.startsWith(documentEvent) ? e.type.slice(documentEvent.length) : "";
      if (!takes.includes(change)) throw new BadEvent(`${name} doesn't take an event of type ${e.type}`);
      const path = e.subject.startsWith("documents/") ? e.subject.slice("documents/".length) : "";
      if (!path) throw new BadEvent(`the subject ${JSON.stringify(e.subject)} is not a document's: documents/{path}`);
      if (!fits(path)) throw new BadEvent(`the document ${path} doesn't fit the function's path ${pattern}`);
      if (isFirstGen(endpoint)) {
        const { name: resource, oldValue = {}, value = {} } = images(e, change, path);
        return firstCall(fn, e, `google.firestore.document.${firstKinds[kind]}`, "firestore.googleapis.com", resource, documentEventJSON({ oldValue, value }));
      }
      const event = toFirebase(e, trigger.eventType, change, path, decodes);
      return async () => void (await fn(event));
    },
  };
}

/** Whether a document's path fits a path pattern of Eventarc: {name}, {name=glob}, {name=**}, * within a segment and ** for any number of them. */
function pathMatcher(pattern: string): (path: string) => boolean {
  const literal = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  let re = "";
  for (const segment of pattern.split("/")) {
    const glob = segment.replace(/\{[^/{}=]+(?:=([^/{}]*))?\}/g, (_, g?: string) => g ?? "*");
    re += glob.includes("**") ? "(?:/[^/]+)*" : `/${glob === "*" ? "[^/]+" : glob.split("*").map(literal).join("[^/]*")}`;
  }
  const whole = new RegExp(`^${re}$`, "s");
  return (path) => whole.test(`/${path}`);
}

const projectOf = (e: CloudEvent): string => process.env.GCLOUD_PROJECT || /\/projects\/([^/]+)/.exec(e.source)?.[1] || "flyerbase";

/** The database that the event comes from. Flyerbase's default one has no brackets. */
function databaseOf(e: CloudEvent): string {
  const name = /\/databases\/([^/]+)$/.exec(e.source)?.[1];
  return name === undefined || name === "default" ? "(default)" : name;
}

/** The document's name, and the document before the change and after it, as far as there is one. */
function images(e: CloudEvent, change: string, path: string): { name: string; oldValue?: EventDocument; value?: EventDocument } {
  const name = `projects/${projectOf(e)}/databases/${databaseOf(e)}/documents/${path}`;
  const [second, fraction] = normTime(e.time).split(/[.Z]/);
  const time = new Timestamp(Date.parse(`${second}Z`) / 1000, Number(fraction));
  const image = (key: "old" | "new"): EventDocument => {
    const body = isMap(e.data) ? e.data : {};
    const { [key]: data = {}, types = {} } = body; // an empty document is left out
    if (!isMap(data)) throw new BadEvent(`the event's ${key} is not a document`);
    if (!isMap(types)) throw new BadEvent("the event's types is not a map");
    // Flyerbase's events don't have the times of the documents, only their own.
    return { name, data: typed(data, types), time };
  };
  return {
    name,
    ...(change === "created" ? {} : { oldValue: image("old") }),
    ...(change === "created" || change === "updated" ? { value: image("new") } : {}),
  };
}

/** The event that Firebase sends for the change. */
function toFirebase(e: CloudEvent, type: string, change: string, path: string, decodes: boolean): Record<string, unknown> {
  const project = projectOf(e);
  const database = databaseOf(e);
  const { oldValue, value } = images(e, change, path);
  return {
    specversion: "1.0",
    id: e.id,
    source: `//firestore.googleapis.com/projects/${project}/databases/${database}`,
    type,
    subject: e.subject,
    time: e.time,
    ...(e.traceparent && { traceparent: e.traceparent }),
    datacontenttype: "application/protobuf",
    project,
    location: "",
    database,
    namespace: "(default)",
    // firebase-functions makes authType and authId of these.
    ...(type !== withoutAuth(type) && { authtype: authTypes.get(e.authtype ?? "") ?? "unknown", ...(e.authid && { authid: e.authid }) }),
    document: decodes ? path.replaceAll("%", "%25") : path,
    data: documentEventData({ oldValue, value }),
  };
}

const isMap = (v: unknown): v is Data => typeof v === "object" && v !== null && !Array.isArray(v);

/**
 * A document's data with the values that its types (ADR-0016) name. The types
 * are those of the new document. The old one gets the same where its values
 * have the form for it.
 */
function typed(data: Data, types: Data): Data {
  const out = structuredClone(data);
  for (const [path, type] of Object.entries(types)) {
    try {
      decodeData(out, { [path]: String(type) }, (p) => (/^[^/]+\/[^/]+(\/[^/]+\/[^/]+)*$/.test(p) ? new RefPath(p) : undefined));
    } catch {
      // Not base64 or not a place on earth: the value stays as it is.
    }
  }
  return out;
}

/** A file function, which gets the files that the trigger of its Function names, whatever bucket is in its options. */
function onObject(fn: AnyFunction, kind: string, first: boolean): Runnable {
  const name = objectKinds[kind];
  return {
    what: name,
    prepare(e) {
      if (e.type !== objectEvent + kind) throw new BadEvent(`${name} doesn't take an event of type ${e.type}`);
      const event = toStorageEvent(e, kind);
      if (first) {
        process.env.FIREBASE_CONFIG ||= configOfProject(projectOf(e)); // it asks for the default bucket at every event
        const { bucket, name, size, generation = "", timeCreated } = event.data;
        return firstCall(fn, e, `google.storage.object.${firstKinds[kind]}`, "storage.googleapis.com", `projects/_/buckets/${bucket}/objects/${name}`, {
          ...event.data, kind: "storage#object", id: `${bucket}/${name}/${generation}`, size: String(size), updated: timeCreated,
        });
      }
      return async () => void (await fn(event));
    },
  };
}

/** The event that Firebase sends for a file. What Flyerbase doesn't know of the file is left out. */
function toStorageEvent(e: CloudEvent, kind: string) {
  const payload = isMap(e.data) ? e.data : {};
  const text = (key: string): string | undefined => {
    const v = payload[key];
    if (v !== undefined && v !== null && typeof v !== "string") throw new BadEvent(`the event's ${key} is not a text`);
    return v || undefined;
  };
  const [bucket, name] = [text("bucket"), text("name")];
  if (!bucket || !name) throw new BadEvent(`the event's data has no ${bucket ? "name" : "bucket"}`);
  // A header loses the spaces at its end.
  const spaces = /[ \t]+$/;
  if (e.subject.replace(spaces, "") !== `buckets/${bucket}/objects/${name}`.replace(spaces, "")) {
    throw new BadEvent(`the subject ${JSON.stringify(e.subject)} is not that of the file ${name} in the bucket ${bucket}: buckets/{bucket}/objects/{name}`);
  }
  const { size } = payload;
  if (typeof size !== "number" || size < 0) throw new BadEvent("the event's size is not a number of bytes");
  const [contentType, md5Hash, generation] = [text("contentType"), text("md5Hash"), text("generation")];
  return {
    specversion: "1.0",
    id: e.id,
    source: `//storage.googleapis.com/projects/_/buckets/${bucket}`,
    type: storageEvent + kind,
    subject: `objects/${name}`,
    time: e.time,
    ...(e.traceparent && { traceparent: e.traceparent }),
    datacontenttype: "application/json",
    bucket,
    data: {
      bucket,
      name,
      size,
      ...(contentType && { contentType }),
      ...(md5Hash && { md5Hash }),
      ...(generation && { generation }),
      timeCreated: text("timeCreated") ?? e.time,
    },
  };
}

/** A function of a topic, which gets the messages of the topic that the trigger of its Function names, whatever topic is in its code. */
function onMessage(fn: AnyFunction, first: boolean): Runnable {
  return {
    what: "onMessagePublished",
    prepare(e) {
      if (e.type !== topicPublished) throw new BadEvent(`onMessagePublished doesn't take an event of type ${e.type}`);
      const event = toMessageEvent(e);
      if (first) {
        const { data, attributes } = event.data.message;
        return firstCall(fn, e, "google.pubsub.topic.publish", "pubsub.googleapis.com", event.source.replace("//pubsub.googleapis.com/", ""), { data, attributes });
      }
      return async () => void (await fn(event));
    },
  };
}

/** The event that Firebase sends for a message. Pub/Sub has only bytes, so a payload that is JSON comes as its text in base64. */
function toMessageEvent(e: CloudEvent) {
  const { topic, message } = e.data as Data;
  if (typeof topic !== "string" || e.subject !== `topics/${topic}`) throw new BadEvent(`the subject ${JSON.stringify(e.subject)} is not that of the event's topic: topics/{topic}`);
  if (!isMap(message)) throw new BadEvent("the event has no message");
  const { json, data, attributes = {}, messageId = e.id, publishTime = e.time } = message;
  if (data !== undefined && typeof data !== "string") throw new BadEvent("the message's data is not base64");
  if (!isMap(attributes)) throw new BadEvent("the message's attributes is not a map");
  const project = projectOf(e);
  return {
    specversion: "1.0",
    id: e.id,
    source: `//pubsub.googleapis.com/projects/${project}/topics/${topic}`,
    type: messagePublished,
    time: e.time,
    ...(e.traceparent && { traceparent: e.traceparent }),
    datacontenttype: "application/json",
    data: {
      message: {
        data: json === undefined ? (data ?? "") : Buffer.from(JSON.stringify(json)).toString("base64"),
        attributes,
        messageId,
        publishTime,
      },
      // Each Function has a subscription of its own.
      subscription: `projects/${project}/subscriptions/${process.env.FLYERBASE_FUNCTION || topic}`,
    },
  };
}

/** The names that Firebase has for the identity providers of its own, and for a phone number. */
export const providerIds: Record<string, string> = { "https://accounts.google.com": "google.com", "https://appleid.apple.com": "apple.com", phone: "phone" };

/** A function of users, which gets a user's record. Of somebody who was deleted Flyerbase keeps the uid only (ADR-0014). */
function onUser(fn: AnyFunction, type: string, first: boolean): Runnable {
  const { v1, v2, takes } = userEvents[type];
  const name = first ? v1 : v2;
  return {
    what: first ? `auth.user().${name}` : name,
    prepare(e) {
      if (e.type !== takes) throw new BadEvent(`${name} doesn't take an event of type ${e.type}`);
      const user = e.data as Data;
      if (typeof user.uid !== "string" || e.subject !== `users/${user.uid}`) throw new BadEvent(`the subject ${JSON.stringify(e.subject)} is not that of the event's user: users/{uid}`);
      const project = `projects/${projectOf(e)}`;
      if (first) return firstCall(fn, e, `google.firebase.auth.user.${v1 === "onCreate" ? "create" : "delete"}`, "firebaseauth.googleapis.com", project, toUserRecord(user));
      const event = {
        specversion: "1.0", id: e.id, source: `//identitytoolkit.googleapis.com/${project}`, type, subject: e.subject, time: e.time,
        ...(e.traceparent && { traceparent: e.traceparent }),
        datacontenttype: "application/json",
        data: { [v2 === "onUserCreated" ? "value" : "oldValue"]: toUserRecord(user) },
      };
      return async () => void (await fn(event));
    },
  };
}

/** The user as Firebase's event has them. firebase-functions fills in what is missing. */
export function toUserRecord(user: Data): Data {
  const { uid, email, emailVerified, displayName, disabled, roles, claims, createdAt, providers } = user;
  const links = (Array.isArray(providers) ? providers : []).filter(isMap);
  const phone = links.find((l) => l.issuer === "phone")?.sub;
  const customClaims = { ...(isMap(claims) ? claims : {}), ...(Array.isArray(roles) && roles.length > 0 ? { roles } : {}) };
  return {
    uid,
    ...(email ? { email } : {}),
    ...(emailVerified ? { emailVerified } : {}),
    ...(displayName ? { displayName } : {}),
    ...(disabled ? { disabled } : {}),
    ...(phone ? { phoneNumber: phone } : {}),
    ...(Object.keys(customClaims).length > 0 ? { customClaims } : {}),
    ...(typeof createdAt === "string" ? { metadata: { createdAt, lastSignedInAt: createdAt } } : {}),
    providerData: links.map(({ issuer, sub }) => ({ providerId: providerIds[String(issuer)] ?? String(issuer), uid: sub })),
  };
}

/** The kinds of events as the 1st generation names them. */
const firstKinds: Record<string, string> = { created: "create", updated: "update", deleted: "delete", written: "write", finalized: "finalize" };

/** The call of a 1st gen function, which gets the data of an event and its context. */
function firstCall(fn: AnyFunction, e: CloudEvent, eventType: string, service: string, name: string, data: unknown): () => Promise<void> {
  process.env.GCLOUD_PROJECT ||= projectOf(e); // it asks for this at every event
  const context = { eventId: e.id, timestamp: e.time, eventType, resource: { service, name } };
  return async () => void (await fn(data, context));
}

/** A 1st gen schedule, which Firebase fires with a message of a topic of its own. */
function firstSchedule(fn: AnyFunction): Runnable {
  return {
    what: "onRun",
    prepare(e) {
      if (e.type !== scheduleFired) throw new BadEvent(`onRun doesn't take an event of type ${e.type}`);
      return firstCall(fn, e, "google.pubsub.topic.publish", "pubsub.googleapis.com", `projects/${projectOf(e)}/topics/firebase-schedule-${e.subject.replace(/^schedules\//, "")}`, {});
    },
  };
}

/** Cloud Scheduler calls a schedule function by HTTP, and so does this. */
function schedule(fn: AnyFunction): Runnable {
  return {
    what: "onSchedule",
    prepare(e) {
      if (e.type !== scheduleFired) throw new BadEvent(`onSchedule doesn't take an event of type ${e.type}`);
      const headers: Record<string, string> = {
        "x-cloudscheduler-jobname": e.subject.replace(/^schedules\//, ""),
        "x-cloudscheduler-scheduletime": e.time,
        ...(e.traceparent && { traceparent: e.traceparent }),
      };
      return async () => {
        let status = 200;
        const res = {
          status(code: number) {
            status = code;
            return res;
          },
          send: () => res,
          end: () => res,
        };
        await fn({ headers, header: (k: string) => headers[k.toLowerCase()] }, res);
        // It has logged the error's message itself, and keeps the error.
        if (status >= 300) throw new Error(`the schedule function answered ${status}: its error is in the log above`);
      };
    },
  };
}

/**
 * A header's text. Flyerbase sends UTF-8, such as a document's name, and Node
 * reads every byte as a character.
 */
function header(h: IncomingHttpHeaders, k: string): string {
  const v = h[k];
  const raw = (Array.isArray(v) ? v[0] : v) ?? "";
  try {
    return new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(Buffer.from(raw, "latin1"));
  } catch {
    return raw;
  }
}

/** Date.parse alone takes February 30 for March 2. */
function isTime(text: string): boolean {
  const day = /^\d{4}-\d\d-\d\d(?=T)/.exec(text)?.[0];
  if (!day || Number.isNaN(Date.parse(text))) return false;
  const start = Date.parse(`${day}T00:00:00Z`);
  return !Number.isNaN(start) && new Date(start).toISOString().startsWith(day);
}

function readEvent(h: IncomingHttpHeaders, body: string): CloudEvent {
  const e = { id: header(h, "ce-id"), type: header(h, "ce-type"), source: header(h, "ce-source"), subject: header(h, "ce-subject"), time: header(h, "ce-time") };
  const missing = (["id", "type", "subject", "time"] as const).filter((k) => !e[k]);
  if (missing.length) throw new BadEvent(`not a CloudEvent in binary mode: no ${missing.map((k) => `ce-${k}`).join(", ")}`);
  // A dry run is to change nothing, and the function would do what it always does.
  if (header(h, "ce-flyerbasedryrun") === "true") throw new BadEvent("a function that runs as it is can't make a dry run");
  if (!isTime(e.time)) throw new BadEvent(`ce-time ${JSON.stringify(e.time)} is not a time`);
  let data: unknown = {};
  try {
    if (body.trim()) data = JSON.parse(body);
  } catch (err) {
    throw new BadEvent(`the event's data is not JSON: ${(err as Error).message}`);
  }
  if (!isMap(data)) throw new BadEvent("the event's data is not a JSON object");
  return {
    ...e, specversion: header(h, "ce-specversion"), deliveryAttempt: header(h, "flyerbase-delivery-attempt"), traceparent: header(h, "traceparent") || undefined,
    authtype: header(h, "ce-authtype") || undefined, authid: header(h, "ce-authid") || undefined, data,
  };
}

/**
 * A task event: CloudEvent 1.0 with ce-source, and any JSON as the body, or
 * none. Empty is a task without data.
 */
function readTaskEvent(h: IncomingHttpHeaders, body: string): CloudEvent {
  const specversion = header(h, "ce-specversion");
  if (!specversion) throw new BadEvent("not a CloudEvent in binary mode: no ce-specversion");
  if (specversion !== "1.0") throw new BadEvent(`ce-specversion ${JSON.stringify(specversion)} is not 1.0`);
  const e = { id: header(h, "ce-id"), type: header(h, "ce-type"), source: header(h, "ce-source"), subject: header(h, "ce-subject"), time: header(h, "ce-time") };
  const missing = (["id", "type", "source", "subject", "time"] as const).filter((k) => !e[k]);
  if (missing.length) throw new BadEvent(`not a CloudEvent in binary mode: no ${missing.map((k) => `ce-${k}`).join(", ")}`);
  if (header(h, "ce-flyerbasedryrun") === "true") throw new BadEvent("a function that runs as it is can't make a dry run");
  if (!isTime(e.time)) throw new BadEvent(`ce-time ${JSON.stringify(e.time)} is not a time`);
  let data: unknown = null;
  try {
    if (body.trim()) data = JSON.parse(body);
  } catch (err) {
    throw new BadEvent(`the event's data is not JSON: ${(err as Error).message}`);
  }
  return { ...e, specversion, deliveryAttempt: header(h, "flyerbase-delivery-attempt"), traceparent: header(h, "traceparent") || undefined, data };
}

/** The queue of a task subject tasks/{queue}, with one segment and a name. */
function taskQueue(subject: string): string {
  const m = /^tasks\/([^/]+)$/.exec(subject);
  if (!m) throw new BadEvent(`the subject ${JSON.stringify(subject)} is not a task's: tasks/{queue}`);
  return m[1];
}

/** retryCount is 0 on the first delivery, from Flyerbase-Delivery-Attempt, and 0 without it. */
function retryCountOf(attempt: string): number {
  if (!attempt) return 0;
  const n = Number(attempt);
  if (!Number.isInteger(n) || n < 1) return 0;
  return n - 1;
}

/**
 * A function made with onTaskDispatched. retryConfig and rateLimits of its
 * options do nothing: the Function file has the rate and the tries, and
 * deliveries are not queued or throttled here.
 */
function onTask(fn: AnyFunction, first: boolean): Runnable {
  let started: Promise<void> | undefined;
  const start = () => {
    if (!started) {
      started = initTaskFunction(fn).catch((err) => {
        started = undefined;
        throw err;
      });
    }
    return started;
  };
  return {
    what: "onTaskDispatched",
    read: readTaskEvent,
    prepare(e) {
      if (e.type !== taskDispatched) throw new BadEvent(`onTaskDispatched doesn't take an event of type ${e.type}`);
      const queueName = taskQueue(e.subject);
      const retryCount = retryCountOf(e.deliveryAttempt);
      const headers: Record<string, string> = {
        "x-cloudtasks-queuename": queueName,
        "x-cloudtasks-taskname": e.id,
        "x-cloudtasks-taskretrycount": String(retryCount),
        "x-cloudtasks-tasketa": e.time,
      };
      const context = {
        queueName,
        id: e.id,
        scheduledTime: e.time,
        retryCount,
        headers,
      };
      if (first) return async () => void (await fn.run!(e.data, context));
      const request = { data: e.data, ...context };
      return async () => {
        await start();
        const run = typeof fn.run === "function" ? fn.run : fn;
        await run(request);
      };
    },
  };
}

/**
 * firebase-functions runs onInit from the exported function, not from .run.
 * A request that isn't a task still runs that callback, and doesn't call the
 * handler. The same promise is kept so that later tasks wait for it and don't
 * start it again.
 */
export async function initTaskFunction(fn: AnyFunction): Promise<void> {
  const headers: Record<string, string> = {};
  const req = {
    method: "GET",
    url: "/",
    headers,
    body: undefined as unknown,
    header(name: string) {
      return headers[name.toLowerCase()];
    },
  };
  const res = {
    statusCode: 200,
    status(code: number) {
      this.statusCode = code;
      return this;
    },
    send() {
      return this;
    },
    end() {
      return this;
    },
    setHeader() {
      return this;
    },
  };
  await fn(req, res);
}

/**
 * The server that runs one function: 204 when the function is done, 400 for an
 * event that it isn't for, which the dispatcher doesn't send again, and 500 when
 * the function fails, so that it does.
 */
export function functionServer(name: string, run: Runnable): Server {
  return createServer((req, res) => {
    const answer = (status: number, text?: string) => res.writeHead(status, text === undefined ? {} : { "content-type": "text/plain; charset=utf-8" }).end(text);
    if (req.method !== "POST") {
      req.resume();
      res.setHeader("allow", "POST");
      answer(405, "events come by POST");
      return;
    }
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("error", () => res.destroy()); // the sender has gone
    req.on("end", async () => {
      let id = "";
      try {
        const e = (run.read ?? readEvent)(req.headers, Buffer.concat(chunks).toString());
        id = e.id;
        const call = run.prepare(e);
        await call();
        answer(204);
      } catch (err) {
        if (err instanceof BadEvent) {
          console.error(`${name}: event ${id || "without an id"} refused: ${err.message}`);
          answer(400, err.message);
          return;
        }
        console.error(`${name}: event ${id} failed:`, err);
        answer(500, `${name} failed: its error is in the log`);
      }
    });
  });
}
