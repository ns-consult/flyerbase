// A server-sent events reader over fetch, because the browser's EventSource
// cannot send an Authorization header.

export interface SSEEvent {
  id: string;
  event: string;
  data: string;
}

/** Reads events from a response body until it ends or the signal aborts. */
export async function* readEvents(body: ReadableStream<Uint8Array>): AsyncGenerator<SSEEvent> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  let ev: SSEEvent = { id: "", event: "message", data: "" };
  let hasData = false;
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) return;
      buf += decoder.decode(value, { stream: true });
      let nl: number;
      while ((nl = buf.search(/\r\n|\r|\n/)) >= 0) {
        if (buf[nl] === "\r" && nl === buf.length - 1) break; // maybe \r\n split across chunks
        const line = buf.slice(0, nl);
        buf = buf.slice(nl + (buf.startsWith("\r\n", nl) ? 2 : 1));
        if (line === "") {
          if (hasData) yield ev;
          ev = { id: ev.id, event: "message", data: "" };
          hasData = false;
          continue;
        }
        if (line.startsWith(":")) continue;
        const colon = line.indexOf(":");
        const field = colon < 0 ? line : line.slice(0, colon);
        let val = colon < 0 ? "" : line.slice(colon + 1);
        if (val.startsWith(" ")) val = val.slice(1);
        switch (field) {
          case "id":
            ev.id = val;
            break;
          case "event":
            ev.event = val;
            break;
          case "data":
            ev.data = hasData ? ev.data + "\n" + val : val;
            hasData = true;
            break;
        }
      }
    }
  } finally {
    reader.releaseLock();
  }
}

/**
 * eventPosition is an event id as one log position. On a sharded database a
 * query listener's ids hold one sequence per shard (such as "12.0.7.30");
 * the position every shard has passed is then min * shards (ADR-0013).
 */
export function eventPosition(id: string): number {
  if (!id.includes(".")) return Number(id);
  const parts = id.split(".").map(Number);
  return Math.min(...parts) * parts.length;
}
