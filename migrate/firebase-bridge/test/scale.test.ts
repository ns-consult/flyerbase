// The programs behind the README's figures, on a small scale, so that they go on working.
import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { pg, startEmulator } from "./emulator.js";
import { run as compare } from "./scale/parity.js";
import { run as mirror } from "./scale/rate.js";

describe("the programs that measure", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  test("a comparison finds what differs, and the cutover check passes", async () => {
    const f = await compare(2000, 100, 200);
    assert.equal(f.differences, 12, JSON.stringify(f));
    assert.equal(f.cutover?.status, "verified", JSON.stringify(f));
  });

  test("writes arrive, alone and in groups", async () => {
    const emu = await startEmulator();
    try {
      for (const size of [1, 5]) {
        const f = await mirror(emu, 50, 1, size, `small-${size}`);
        assert.ok(f.mirrored > 0 && f.lagP50 > 0 && f.lagMax >= f.lagP99, JSON.stringify(f));
      }
    } finally {
      await emu.stop();
    }
  });
});
