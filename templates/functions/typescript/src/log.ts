// One JSON line per call, with the fields that log services read (severity,
// message), the function and its revision. Lines written while handle runs also have
// the trace of the write that the event is about.
import { AsyncLocalStorage } from "node:async_hooks";

const trace = new AsyncLocalStorage<string>();

/** log({ message: "card refused", severity: "WARNING", code: "E42" }); severity is INFO if there is none. */
export function log(fields: Record<string, unknown>): void {
  console.log(JSON.stringify({
    severity: "INFO", project: process.env.FLYERBASE_PROJECT, env: process.env.FLYERBASE_ENV,
    function: process.env.FLYERBASE_FUNCTION, revision: process.env.K_REVISION,
    trace_id: trace.getStore() || undefined, ...fields,
  }));
}

/** Runs f so that its lines have the trace id of the event's traceparent. */
export function withTrace<T>(traceparent: unknown, f: () => Promise<T>): Promise<T> {
  const parts = typeof traceparent === "string" ? traceparent.split("-") : [];
  return trace.run(parts.length >= 4 ? parts[1] : "", f);
}
