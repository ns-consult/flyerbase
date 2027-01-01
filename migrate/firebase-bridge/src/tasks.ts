// Server code that adds tasks for onTaskDispatched functions, with the names and
// error codes of firebase-admin/functions, over Flyerbase's task queues
// (docs/functions.md, "Task queues"). Import it from "@flyerbase/firebase-bridge/tasks".

import { functionName } from "./function-name.js";
import { podToken } from "./token.js";

/** Why a task wasn't added. The codes are Firebase's. */
export class FunctionsError extends Error {
  constructor(
    /** e.g. functions/task-already-exists */
    readonly code: string,
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options);
    this.name = "FunctionsError";
  }
}

export interface QueuesOptions {
  /** Base URL of the Data API. Without it, FLYERBASE_DATA_URL. */
  url?: string;
  /** Gives a token that the rules let add tasks. Without it, FLYERBASE_TOKEN, or the pod's own is exchanged at FLYERBASE_AUTH_URL. */
  token?: () => Promise<string>;
}

export interface TaskOptions {
  /** A task with the id of another one is refused while that one is there, and for 10 minutes after. */
  id?: string;
  /** At most 30 days ahead. */
  scheduleTime?: Date;
  scheduleDelaySeconds?: number;
  /** Does nothing: spec.timeout of the Function counts. */
  dispatchDeadlineSeconds?: number;
  /** Does nothing: the queue knows its Function. */
  uri?: string;
}

const codes: Record<number, string> = {
  400: "functions/invalid-argument",
  401: "functions/unauthenticated",
  403: "functions/permission-denied",
};

// eslint-disable-next-line @typescript-eslint/no-explicit-any
export class TaskQueue<Args = Record<string, any>> {
  constructor(
    /** The queue's name on Flyerbase. */
    readonly name: string,
    private readonly api: () => { url: string; token: () => Promise<string> },
  ) {}

  async enqueue(data: Args, options: TaskOptions = {}): Promise<void> {
    for (const name of Object.keys(options)) {
      if (!["id", "scheduleTime", "scheduleDelaySeconds", "dispatchDeadlineSeconds", "uri"].includes(name) && options[name as keyof TaskOptions] !== undefined) {
        throw new FunctionsError("functions/invalid-argument", `a task on Flyerbase has no ${name}. Put what the function needs into the data`);
      }
    }
    const { id, scheduleTime, scheduleDelaySeconds } = options;
    if (scheduleTime !== undefined && !(scheduleTime instanceof Date && !Number.isNaN(scheduleTime.getTime()))) {
      throw new FunctionsError("functions/invalid-argument", "scheduleTime has to be a valid Date");
    }
    const { url, token } = this.api();
    let status: number;
    let answer: { duplicate?: boolean; error?: string };
    try {
      const res = await fetch(`${url}/v1/queues/${encodeURIComponent(this.name)}/tasks`, {
        method: "POST",
        headers: { Authorization: `Bearer ${await token()}`, "Content-Type": "application/json" },
        body: JSON.stringify({ data: data ?? null, id, scheduleTime, scheduleDelaySeconds }),
        signal: AbortSignal.timeout(30_000),
      });
      status = res.status;
      answer = (await res.json()) as typeof answer;
    } catch (err) {
      throw new FunctionsError("functions/internal-error", `adding a task to ${this.name}: ${err instanceof Error ? err.message : String(err)}`, { cause: err });
    }
    if (status !== 201) throw new FunctionsError(codes[status] ?? "functions/internal-error", `adding a task to ${this.name}: ${status} ${answer.error ?? ""}`.trim());
    if (answer.duplicate) throw new FunctionsError("functions/task-already-exists", `a task with the id ${id} is in ${this.name} already, or was less than 10 minutes ago`);
  }

  /** Always fails: only the command line tool takes a task out of its queue. */
  async delete(_id: string): Promise<never> {
    throw new FunctionsError("functions/failed-precondition", `a program can't take a task out of its queue on Flyerbase. Somebody can, with: flyerbase tasks delete ${this.name} ID`);
  }
}

/** The Functions of firebase-admin/functions, for Flyerbase's task queues. */
export class Functions {
  #api: { url: string; token: () => Promise<string> } | undefined;

  constructor(private readonly options: QueuesOptions = {}) {}

  /**
   * The queue of the function with this name, as Firebase has it: placeOrder,
   * admin-cleanUp for one in a group, or locations/{region}/functions/{name}.
   * Flyerbase has no regions.
   */
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  taskQueue<Args = Record<string, any>>(name: string, scope?: unknown): TaskQueue<Args> {
    const own = /^(?:(?:projects\/[^/]+\/)?locations\/[^/]+\/functions\/)?([^/]+)$/.exec(name)?.[1];
    if (own === undefined) throw new FunctionsError("functions/invalid-argument", `${JSON.stringify(name)} is not a function's name`);
    const where = typeof scope === "object" && scope !== null ? (scope as { scope?: unknown }).scope : scope;
    if (where !== undefined && where !== "current" && where !== "global") {
      throw new FunctionsError("functions/invalid-argument", "Flyerbase runs no Firebase Extensions, so they have no queues");
    }
    // Only at the first task: a codebase is also loaded where nothing of this is set.
    return new TaskQueue<Args>(functionName(own), () => (this.#api ??= connect(this.options)));
  }
}

function connect(opts: QueuesOptions): { url: string; token: () => Promise<string> } {
  const { FLYERBASE_DATA_URL, FLYERBASE_TOKEN: fixed, FLYERBASE_AUTH_URL: auth } = process.env;
  const url = (opts.url ?? FLYERBASE_DATA_URL ?? "").replace(/\/+$/, "");
  if (!url) throw new Error("getFunctions needs FLYERBASE_DATA_URL, the address of the Data API");
  if (opts.token) return { url, token: opts.token };
  if (fixed) return { url, token: async () => fixed };
  if (!auth) throw new Error("getFunctions needs FLYERBASE_AUTH_URL, the address of the Auth API, to get a token");
  return { url, token: podToken(auth) };
}

let own: Functions | undefined;

/**
 * Adds tasks as the function or the pod that it runs in. An app of firebase-admin
 * may be given, as in Firebase's getFunctions(app), and makes no difference.
 */
export function getFunctions(_app?: unknown): Functions {
  return (own ??= new Functions());
}
