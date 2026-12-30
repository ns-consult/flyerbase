// node render.js ANSWER.json OUTDIR
//
// Records the film of a release: OUTDIR/TASK.mp4 for each change that brings a story, and
// OUTDIR/release.mp4 with all of it. ANSWER.json is what the desk answers to desk_changes
// with "released". Needs playwright with its Chromium, and ffmpeg.
"use strict";
const { chromium } = require("playwright");
const { execFileSync, spawn } = require("child_process");
const { once } = require("events");
const fs = require("fs"), path = require("path");
const { filmOf, partsOf, draw } = require("./film.js");

const FPS = 30;
const [answer, out] = process.argv.slice(2);

async function record(page, film, [name, seconds]) {
  const ff = spawn("ffmpeg", ["-y", "-loglevel", "error", "-f", "image2pipe", "-c:v", "mjpeg", "-r", FPS, "-i", "-", "-c:v", "libx264", "-preset", "medium",
    "-crf", "19", "-pix_fmt", "yuv420p", "-r", FPS, "-movflags", "+faststart", path.join(out, name + ".mp4")], { stdio: ["pipe", "inherit", "inherit"] });
  const closed = once(ff, "close");
  let was = null, frame;
  for (let i = 0; i < Math.round(seconds * FPS); i++) {
    const html = draw(film, name, i / FPS);
    if (html !== was) { // most frames are like the one before
      await page.evaluate(async (h) => { document.getElementById("s").innerHTML = h; await Promise.all([...document.images].map((x) => x.decode())); }, html);
      frame = await page.screenshot({ type: "jpeg", quality: 93 });
      was = html;
    }
    if (!ff.stdin.write(frame)) await once(ff.stdin, "drain");
  }
  ff.stdin.end();
  const [code] = await closed;
  if (code !== 0) throw new Error(`ffmpeg ended with ${code} on ${name}`);
  console.log(`${name}: ${Math.round(seconds)} s`);
}

(async () => {
  const film = filmOf(JSON.parse(fs.readFileSync(answer, "utf8")));
  if (!film.stories.length) { console.log("No change of this release brings a story, so there is nothing to record."); return; }
  fs.mkdirSync(out, { recursive: true });
  const browser = await chromium.launch(), parts = partsOf(film), left = [...parts];
  try {
    await Promise.all([1, 2, 3].map(async () => {
      const page = await browser.newPage({ viewport: { width: 1920, height: 1080 } });
      await page.goto("file://" + path.join(__dirname, "film.html"));
      await page.evaluate(() => document.fonts.ready);
      for (let part; (part = left.shift());) await record(page, film, part);
    }));
  } finally { await browser.close(); }
  const list = path.join(out, "parts.txt");
  fs.writeFileSync(list, parts.map(([name]) => `file '${name}.mp4'`).join("\n"));
  execFileSync("ffmpeg", ["-y", "-loglevel", "error", "-f", "concat", "-i", list, "-c", "copy", "-movflags", "+faststart", path.join(out, "release.mp4")]);
  for (const name of ["head.mp4", "rest.mp4", "last.mp4", "parts.txt"]) fs.rmSync(path.join(out, name), { force: true });
})().catch((e) => { console.error(e); process.exit(1); });
