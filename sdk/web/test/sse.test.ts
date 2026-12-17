import { test } from "node:test";
import assert from "node:assert/strict";
import { readEvents, type SSEEvent } from "../src/sse.js";

function stream(chunks: string[]): ReadableStream<Uint8Array> {
  const enc = new TextEncoder();
  return new ReadableStream({
    start(c) {
      for (const ch of chunks) c.enqueue(enc.encode(ch));
      c.close();
    },
  });
}

test("parses events split across chunks", async () => {
  const got: SSEEvent[] = [];
  for await (const ev of readEvents(stream(["id: 3\nevent: chan", "ge\ndata: {\"a\":1}\n", "\n: comment\nid: 4\r", "\ndata: x\ndata: y\n\n"]))) {
    got.push(ev);
  }
  assert.deepEqual(got, [
    { id: "3", event: "change", data: '{"a":1}' },
    { id: "4", event: "message", data: "x\ny" },
  ]);
});
