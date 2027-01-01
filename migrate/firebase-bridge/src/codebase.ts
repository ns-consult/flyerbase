// Turns the functions that a Firebase codebase exports into Function resources
// of Flyerbase (docs/functions.md), with the options that the code gives them.
// `firebase deploy` reads the same descriptions, __endpoint of each export.

import { blocking } from "./run-blocking.js";
import { callable } from "./run-callable.js";
import { requestFunction } from "./run-request.js";
import { endpointOf, isMirroring } from "./endpoint.js";
import { noBucket } from "./firebase-config.js";
import { runnable, userEvents, withoutAuth } from "./run-function.js";

export interface CodebaseOptions {
  /** The image with the kit and the app, for all functions. Either this or source. */
  image?: string;
  /** What to build that image from, on the cluster, once for all functions. */
  source?: Source;
  /** Where the app is in the image: a module, or the folder of its package. */
  app: string;
  /** The name of the codebase, which begins the name of its Secret. */
  codebase: string;
  /** The Secret that has the values of defineSecret, under their own names. Default {codebase}-secrets. */
  secret?: string;
  /** Variables for every function. */
  env?: Record<string, string>;
  /** Exports, by their names in the code, that this environment has no function for. */
  leaveOut?: string[];
  /** Flyerbase's bucket for a bucket that the code names, if it isn't the same. */
  buckets?: Record<string, string>;
}

/** spec.source of every function, and where the build puts the kit. */
export interface Source {
  spec: { git: string; revision: string; gitSecretName?: string } | { archive: string };
  /** The folder of the source that is built. Without it the whole source is. */
  path?: string;
  /** Settings for the buildpacks. */
  buildEnv?: Record<string, string>;
  /** The kit's folder, as seen from the folder that is built. */
  kit: string;
}

export interface FunctionResource {
  apiVersion: string;
  kind: "Function";
  metadata: { name: string; annotations: Record<string, string> };
  spec: Record<string, unknown>;
}

export interface Codebase {
  functions: FunctionResource[];
  /** What the code asks for and the functions don't get, and what somebody has to see to. */
  notes: string[];
  /** Exports that Flyerbase can't run. Nothing should be deployed with one of these. */
  refused: string[];
}

type Values = Record<string, unknown>;

/** The annotation with the name that the code exports a function under. */
export const exportAnnotation = "flyerbase.dev/export";

/**
 * The name of a Function for an export: placeOrder is place-order, HTMLToPdf is
 * html-to-pdf, and cleanUp in the group admin is admin-clean-up.
 */
export function functionName(exported: string): string {
  return exported
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/([A-Z])([A-Z][a-z])/g, "$1-$2")
    .replace(/[._$]+/g, "-")
    .replace(/-{2,}/g, "-")
    .replace(/^-+|-+$/g, "")
    .toLowerCase();
}

/** Every function in a module's exports, with the dotted path to it: groups are objects, as for `firebase deploy`. */
export function exportedFunctions(module: Values): Map<string, unknown> {
  const found = new Map<string, unknown>();
  const seen = new Set<unknown>();
  const walk = (o: object, prefix: string) => {
    if (seen.has(o)) return;
    seen.add(o);
    for (const [key, value] of Object.entries(o)) {
      if (typeof value === "function" && "__endpoint" in value) found.set(prefix + key, value);
      else if (typeof value === "object" && value !== null && !Array.isArray(value) && isPlain(value)) walk(value, `${prefix}${key}.`);
    }
  };
  // Node finds only some of a CommonJS module's names; all are on its default.
  const { default: all, ...named } = module;
  if (typeof all === "object" && all !== null) walk(all, "");
  walk(named, "");
  return found;
}

function isPlain(o: object): boolean {
  const proto = Object.getPrototypeOf(o) as object | null;
  return proto === null || Object.getPrototypeOf(proto) === null; // also an ES module's namespace
}

/** What to deploy for the functions that the module exports. */
export function codebase(module: Values, o: CodebaseOptions): Codebase {
  const out: Codebase = { functions: [], notes: [], refused: [] };
  const names = new Map<string, string>();
  const all = exportedFunctions(module);
  const notes = new Map<string, string[]>(); // the exports that each is about
  for (const name of o.leaveOut ?? []) {
    if (!all.has(name)) out.refused.push(`${name} is to be left out, but the code exports no such function`);
  }
  for (const [exported, fn] of [...all].sort(([a], [b]) => (a < b ? -1 : 1))) {
    if (o.leaveOut?.includes(exported)) continue;
    if (isMirroring(fn)) {
      const note = "stays on Firebase, since it copies from there to Flyerbase";
      notes.set(note, [...(notes.get(note) ?? []), exported]);
      continue;
    }
    const name = functionName(exported);
    const other = names.get(name);
    if (!/^[a-z]([a-z0-9-]*[a-z0-9])?$/.test(name) || name.length > 63) {
      out.refused.push(`${exported}: "${name}" can't be the name of a Function: it needs a letter at the start and at most 63 letters, digits and dashes`);
      continue;
    }
    if (other !== undefined) {
      out.refused.push(`${exported} and ${other} would both be the Function ${name}: give one of them another name`);
      continue;
    }
    names.set(name, exported);
    try {
      out.functions.push(resource(name, exported, fn, o, (note) => void notes.set(note, [...(notes.get(note) ?? []), exported])));
    } catch (err) {
      out.refused.push(`${exported}: ${(err as Error).message}`);
    }
  }
  out.notes = [...notes].map(([note, of]) => `${of.join(", ")}: ${note}`);
  return out;
}

type Note = (text: string) => void;

function resource(name: string, exported: string, fn: unknown, o: CodebaseOptions, note: Note): FunctionResource {
  const endpoint = settled(endpointOf(fn)) as Values;
  const isCall = callable(fn) !== undefined;
  const isRequest = requestFunction(fn) !== undefined;
  const hook = blocking(exported, fn);
  if (!isCall && !isRequest && !hook) runnable(exported, fn); // throws if the kit can't run it
  const program = `dist/src/${isRequest ? "run-request-main" : "run-function-main"}.js`;
  const spec: Values = o.source
    ? {
        source: {
          ...o.source.spec,
          ...(o.source.path ? { path: o.source.path } : {}),
          codebase: o.codebase,
          ...(o.source.buildEnv && Object.keys(o.source.buildEnv).length > 0 ? { env: Object.entries(o.source.buildEnv).map(([k, value]) => ({ name: k, value })) } : {}),
        },
        // What the buildpacks set up, node_modules among it, is there only for what their launcher starts.
        command: ["/cnb/lifecycle/launcher"],
        args: ["node", `${o.source.kit}/${program}`, o.app, exported],
      }
    : { image: o.image, args: [program, o.app, exported] };

  const env: Values[] = Object.entries(o.env ?? {}).map(([k, value]) => ({ name: k, value }));
  for (const s of (endpoint.secretEnvironmentVariables as { key: string; secret?: string }[] | undefined) ?? []) {
    env.push({ name: s.key, valueFrom: { secretKeyRef: { name: o.secret ?? `${o.codebase}-secrets`, key: s.secret ?? s.key } } });
  }
  if (env.length > 0) spec.env = env;
  if (isCall) {
    for (const k of ["FLYERBASE_ISSUER", "FLYERBASE_AUDIENCE"]) if (!o.env?.[k]) note(`an onCall function needs ${k} to check its callers' tokens: set it in the codebase's .env file`);
  }

  if (typeof endpoint.serviceAccountEmail === "string") {
    spec.serviceAccountName = endpoint.serviceAccountEmail.split("@")[0];
    note(`runs as the Kubernetes ServiceAccount ${String(spec.serviceAccountName)}, which has to be there`);
  }
  const limits: Values = {};
  if (endpoint.availableMemoryMb) limits.memory = `${String(endpoint.availableMemoryMb)}Mi`;
  if (typeof endpoint.cpu === "number") limits.cpu = String(endpoint.cpu);
  else if (endpoint.cpu) note(`cpu: ${text(endpoint.cpu)} has no counterpart`);
  if (Object.keys(limits).length > 0) spec.resources = { limits };
  if (endpoint.timeoutSeconds) {
    spec.timeout = `${String(endpoint.timeoutSeconds)}s`;
    if (Number(endpoint.timeoutSeconds) > 600) note("timeoutSeconds: more than 10 minutes needs a cluster whose operator allows it (docs/functions.md, \"Timeouts\")");
  }
  const scaling: Values = {};
  if (typeof endpoint.minInstances === "number") scaling.minScale = endpoint.minInstances;
  if (endpoint.maxInstances) scaling.maxScale = endpoint.maxInstances;
  if (endpoint.concurrency) scaling.concurrency = endpoint.concurrency;
  // An instance of the 1st generation never has two events at once, and its code may count on that.
  if (endpoint.platform === "gcfv1") scaling.concurrency = 1;
  if (Object.keys(scaling).length > 0) spec.scaling = scaling;

  if (isCall || isRequest) {
    const invoker = (endpoint.httpsTrigger as { invoker?: string[] } | undefined)?.invoker ?? ["public"];
    // Callers go on using the name that Firebase gives it: cleanUp in the group admin is admin-cleanUp.
    const called = exported.replaceAll(".", "-");
    if (invoker.includes("public")) {
      spec.http = called === name ? { public: true } : { public: true, name: called };
      if (!/^[A-Za-z][A-Za-z0-9_-]{0,62}$/.test(called)) throw new Error(`callers can't reach it as "${called}": that needs a letter at the start and at most 63 letters, digits, dashes and underscores`);
    }
    else note(`invoker: ${text(invoker)} has no counterpart, so only what runs in the cluster can call it`);
  } else if (hook) {
    note(`the Auth API has to call it: set hooks.${hook.hook} in its configuration to http://${name}.{namespace}.svc.cluster.local (docs/auth-api.md, "Blocking hooks")`);
    if (!endpoint.minInstances) note("a sign-in waits for it, for 2 seconds at most, so keep one running with minInstances: 1");
  } else {
    trigger(spec, endpoint, o, note);
  }

  // What is left has no counterpart. Firebase's own defaults say nothing.
  if (endpoint.region) note(`region: ${text(endpoint.region)} has no counterpart: it runs where the cluster is`);
  if (endpoint.vpc) note(`vpcConnector: ${text(endpoint.vpc)} has no counterpart: the cluster's network decides`);
  if (endpoint.ingressSettings) note(`ingressSettings: ${text(endpoint.ingressSettings)} has no counterpart: only onRequest and onCall functions are reached from outside`);
  if (endpoint.labels && Object.keys(endpoint.labels).length > 0) note(`labels: ${text(endpoint.labels)} aren't set`);
  for (const k of Object.keys(endpoint)) if (!known.has(k)) note(`${k}: ${text(endpoint[k])} has no counterpart`);
  return { apiVersion: "flyerbase.dev/v1alpha1", kind: "Function", metadata: { name, annotations: { [exportAnnotation]: exported } }, spec };
}

const known = new Set([
  "platform", "availableMemoryMb", "cpu", "timeoutSeconds", "minInstances", "maxInstances", "concurrency", "serviceAccountEmail", "secretEnvironmentVariables",
  "region", "vpc", "ingressSettings", "labels", "httpsTrigger", "callableTrigger", "blockingTrigger", "eventTrigger", "scheduleTrigger", "taskQueueTrigger",
]);

const text = (v: unknown): string => JSON.stringify(v);

/** An endpoint with the value of each parameter, and without what isn't set (null, or a ResetValue). */
function settled(v: unknown): unknown {
  if (typeof v !== "object" || v === null) return v ?? undefined;
  if (Array.isArray(v)) return v.map(settled);
  if (typeof (v as { value?: unknown }).value === "function") return settled((v as { value(): unknown }).value());
  if (v.constructor?.name === "ResetValue") return undefined;
  return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, settled(x)] as const).filter(([, x]) => x !== undefined && x !== ""));
}

const documentEvents: Record<string, string[] | undefined> = { created: ["created"], updated: ["updated"], deleted: ["deleted", "erased"], written: undefined };

function trigger(spec: Values, endpoint: Values, o: CodebaseOptions, note: Note): void {
  const event = endpoint.eventTrigger as { eventType: string; eventFilters?: Record<string, string>; eventFilterPathPatterns?: Record<string, string>; retry?: boolean } | undefined;
  if (event) {
    const kind = withoutAuth(event.eventType).slice(withoutAuth(event.eventType).lastIndexOf(".") + 1);
    const filters = { ...event.eventFilters, ...event.eventFilterPathPatterns };
    if (event.eventType.startsWith("google.cloud.firestore.")) {
      const events = documentEvents[kind];
      spec.trigger = {
        document: {
          ...(filters.database && filters.database !== "(default)" ? { database: filters.database } : {}),
          path: filters.document.replace(/^\/+|\/+$/g, ""),
          ...(events ? { events } : {}),
        },
      };
      if (filters.namespace && filters.namespace !== "(default)") note(`namespace: ${text(filters.namespace)} has no counterpart`);
    } else if (event.eventType.startsWith("google.cloud.storage.")) {
      if (!filters.bucket || filters.bucket === noBucket) throw new Error("names no bucket: name it in the function's options, or in FIREBASE_CONFIG as storageBucket");
      const bucket = o.buckets?.[filters.bucket] ?? filters.bucket;
      if (!/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(bucket)) {
        throw new Error(`the bucket ${bucket}: on Flyerbase a bucket's name has at most 63 lowercase letters, digits and dashes. Say which one it is there with --bucket ${filters.bucket}=NAME`);
      }
      spec.trigger = { storage: { bucket, events: [kind] } };
    } else if (event.eventType === "google.cloud.pubsub.topic.v1.messagePublished") {
      const { topic } = filters;
      if (!/^[A-Za-z][A-Za-z0-9._~+%-]{2,254}$/.test(topic ?? "")) throw new Error(`the topic ${text(topic ?? "")}: a topic's name has 3 to 255 letters, digits and -_.~+%, a letter first`);
      spec.trigger = { topic: { name: topic } };
    } else if (Object.hasOwn(userEvents, event.eventType)) {
      spec.trigger = { user: { events: [userEvents[event.eventType].on] } };
    } else {
      throw new Error(`no trigger is known for events of the type ${event.eventType}`);
    }
    // Firebase doesn't try again unless the code asks for it.
    if (!event.retry) spec.delivery = { maxDeliver: 1 };
    return;
  }
  const schedule = endpoint.scheduleTrigger as { schedule: string; timeZone?: string; retryConfig?: Values } | undefined;
  if (schedule) {
    const when = timetable(schedule.schedule);
    spec.trigger = { schedule: { ...when, ...(schedule.timeZone && "cron" in when ? { timeZone: schedule.timeZone } : {}) } };
    const r = schedule.retryConfig ?? {};
    spec.delivery = { maxDeliver: Number(r.retryCount ?? 0) + 1, ...backoff(Number(r.retryCount ?? 0) + 1, r) };
    if (r.maxRetrySeconds) note(`maxRetrySeconds: ${text(r.maxRetrySeconds)} has no counterpart: the number of tries ends it`);
    return;
  }
  const tasks = endpoint.taskQueueTrigger as { retryConfig?: Values; rateLimits?: Values; invoker?: string[] } | undefined;
  if (tasks) {
    // The queue has the Function's name.
    spec.trigger = { task: {} };
    const r = tasks.retryConfig ?? {};
    const tries = Number(r.maxAttempts ?? 3); // Firebase's default
    if (tries < 1) throw new Error(`retryConfig.maxAttempts: ${text(r.maxAttempts)}: a task needs an end to its tries, so give a number`);
    const limits = tasks.rateLimits ?? {};
    spec.delivery = {
      maxDeliver: tries,
      ...backoff(tries, r),
      ...(limits.maxConcurrentDispatches ? { maxInFlight: limits.maxConcurrentDispatches } : {}),
      ...(limits.maxDispatchesPerSecond ? { rateLimit: `${String(limits.maxDispatchesPerSecond)}/s` } : {}),
    };
    if (r.maxRetrySeconds) note(`maxRetrySeconds: ${text(r.maxRetrySeconds)} has no counterpart: the number of tries ends it`);
    if (tasks.invoker?.length) note(`invoker: ${text(tasks.invoker)} has no counterpart: the rules decide who adds a task (docs/rules.md, "Task queues")`);
    return;
  }
  throw new Error(`no trigger is known for ${Object.keys(endpoint).filter((k) => k.endsWith("Trigger")).join(", ") || "it"}`);
}

/** The waits between tries, as Google's schedules work them out: twice as long up to maxDoublings times, then longer by the same amount. */
function backoff(tries: number, r: Values): { backoff?: string[] } {
  if (tries < 2 || !(r.minBackoffSeconds || r.maxBackoffSeconds)) return {};
  const least = Number(r.minBackoffSeconds ?? 0.1);
  const most = Number(r.maxBackoffSeconds ?? 3600);
  const doublings = Number(r.maxDoublings ?? 16);
  const waits: string[] = [];
  const step = least * 2 ** doublings;
  for (let i = 0, wait = least; i < Math.min(tries - 1, 20); i++) {
    waits.push(`${Math.round(Math.min(wait, most) * 1000)}ms`.replace(/000ms$/, "s"));
    if (i < doublings) wait *= 2;
    else wait += step;
  }
  return { backoff: waits };
}

const weekdays = ["sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"];
const months = ["january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december"];

/** A timetable of Google's (five fields, or words such as "every 5 minutes") as Flyerbase's, whose cron has the seconds first. */
export function timetable(schedule: string): { cron: string } | { every: string } {
  const s = schedule.trim().replace(/\s+/g, " ");
  const fields = s.split(" ");
  if (fields.length === 5 && fields.slice(0, 3).every((f) => /^[\d*][\d*,/-]*$/.test(f))) {
    // Sunday can be 7 in Google's.
    const days = fields[4].split(",").flatMap((part) => {
      const range = /^(\d)-7$/.exec(part);
      if (range) return range[1] === "7" ? ["0"] : range[1] === "0" ? ["*"] : [range[1] === "6" ? "6" : `${range[1]}-6`, "0"];
      return part === "7" ? ["0"] : [part];
    });
    return { cron: ["0", ...fields.slice(0, 4), days.join(",")].join(" ") };
  }
  const lower = s.toLowerCase();
  const no = (why: string) => new Error(`the schedule ${text(schedule)} can't be read: ${why}`);
  const every = /^every (?:(\d+) )?(minute|min|hour)s?(?: (synchronized)| from (\d{1,2}:\d{2}) to (\d{1,2}:\d{2}))?$/.exec(lower);
  if (every && every[1] !== "0") {
    const [, n = "1", unit, synchronized, from = "00:00", to = "23:59"] = every;
    if (!synchronized && !every[4]) return { every: `${n}${unit === "hour" ? "h" : "m"}` };
    const step = Number(n) * (unit === "hour" ? 60 : 1);
    if (synchronized && (24 * 60) % step !== 0) throw no("synchronized needs an interval that a day is a multiple of");
    const [first, last] = [minuteOf(from), minuteOf(to)];
    if (first !== undefined && last !== undefined) {
      const starts: number[] = [];
      for (let t = first; t <= (last < first ? last + 24 * 60 : last); t += step) starts.push(t % (24 * 60));
      const minutes = [...new Set(starts.map((t) => t % 60))];
      const hours = [...new Set(starts.map((t) => Math.floor(t / 60)))];
      // A cron line means each of its minutes in each of its hours.
      if (minutes.length * hours.length !== starts.length) throw no(`no single cron line has just these ${starts.length} starts a day. Often an end a minute earlier is enough, such as "to 13:59" in place of "to 14:00", or two functions`);
      return { cron: `0 ${list(minutes, 60)} ${list(hours, 24)} * * *` };
    }
  }
  const at = /^(?:every ([a-z, ]+?)|(\d{1,2}(?:, ?\d{1,2})*))(?: of ([a-z, ]+))? (\d{1,2}:\d{2})$/.exec(lower);
  const time = at && minuteOf(at[4]);
  if (at && time !== null && time !== undefined && (at[3] || at[1])) {
    const days = !at[1] || at[1] === "day" ? "*" : named(at[1], weekdays, 0);
    const dates = at[2] ? at[2].split(/, ?/).map(Number) : [];
    const inMonths = !at[3] || at[3] === "month" ? "*" : named(at[3], months, 1);
    if (days && inMonths && dates.every((d) => d >= 1 && d <= 31)) {
      return { cron: `0 ${time % 60} ${Math.floor(time / 60)} ${dates.join(",") || "*"} ${inMonths} ${days}` };
    }
  }
  if (/^(\d+(st|nd|rd|th)|first|second|third|fourth|fifth)\b/.test(lower)) throw no('no cron line says "the 2nd monday". Run it every monday, and have the function return on the others');
  throw no('use five cron fields, "every 5 minutes", "every 2 hours", "every day 09:00", "every monday 09:00" or "1,15 of month 09:00"');
}

/** The minute of the day, if it is a time. */
function minuteOf(time: string): number | undefined {
  const [h, m] = time.split(":").map(Number);
  return h < 24 && m < 60 ? h * 60 + m : undefined;
}

/** Names or their first three letters as the numbers of a cron field. */
function named(names: string, all: string[], first: number): string | undefined {
  const found = names.split(/, ?/).map((n) => all.findIndex((a) => a === n || a.slice(0, 3) === n));
  return found.includes(-1) ? undefined : found.map((i) => i + first).join(",");
}

/** Values of a cron field that has `size` of them, as short as it goes. */
function list(values: number[], size: number): string {
  const step = size / values.length;
  if (values.length > 1 && values.every((v, i) => v === i * step)) return step === 1 ? "*" : `*/${step}`;
  return values.sort((a, b) => a - b).join(",");
}

/** Function resources as YAML, one part each. */
export function toYAML(functions: FunctionResource[]): string {
  return functions.map((f) => `---\n${block(f, "")}`).join("");
}

function block(v: object, indent: string): string {
  return Object.entries(v)
    .map(([k, x]) => {
      if (Array.isArray(x) && x.some((e) => typeof e === "object")) {
        return `${indent}${k}:\n${x.map((e: object) => `${indent}  - ${block(e, `${indent}    `).trimStart()}`).join("")}`;
      }
      if (typeof x === "object" && x !== null && !Array.isArray(x) && Object.keys(x as object).length > 0) return `${indent}${k}:\n${block(x as object, `${indent}  `)}`;
      return `${indent}${k}: ${JSON.stringify(x)}\n`; // JSON is YAML
    })
    .join("");
}
