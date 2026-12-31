// Says how the cluster builds a Firebase codebase, from what its folder has here.

import { existsSync, readFileSync, statSync } from "node:fs";
import { join, posix, relative, resolve, sep } from "node:path";
import type { Source } from "./codebase.js";

export interface SourceFlags {
  git?: string;
  revision?: string;
  gitSecret?: string;
  archive?: string;
  /** Where the app's folder is in the source. */
  path?: string;
  /** Build from the root of the source. */
  whole?: boolean;
  /** NAME=VALUE for the buildpacks. */
  buildEnv?: string[];
}

const kit = "node_modules/@flyerbase/firebase-bridge";

/**
 * The source of an app's functions, and where the app is in what is built. The
 * dependencies are installed in the folder that has the kit in its node_modules: the
 * app's own, or one further up in a repository with npm workspaces.
 */
export function sourceOf(folder: string, f: SourceFlags): { source: Source; app: string } {
  const dir = resolve(folder);
  if (!statSync(dir).isDirectory() || !existsSync(join(dir, "package.json"))) throw new Error(`${folder}: want the app's folder, with its package.json`);
  if (f.git && !f.revision) throw new Error("--git needs --revision: name a commit, so that every function gets the same code");
  if (!f.git && (f.revision || f.gitSecret)) throw new Error("--revision and --git-secret are for --git");
  const at = posix.normalize(f.path ?? ".").replace(/\/$/, "");
  if (at.startsWith("..") || at.startsWith("/")) throw new Error(`--path ${String(f.path)}: want a folder of the source, such as functions`);
  if (f.whole && at === ".") throw new Error("--whole-source needs --path: where the app is in the source");
  const app = f.whole ? at : ".";

  // How far up from the app the build can reach.
  const up = app === "." ? 0 : app.split("/").length;
  let installed: string | undefined;
  for (let i = 0; i <= up && installed === undefined; i++) {
    const here = resolve(dir, ...Array<string>(i).fill(".."));
    if (existsSync(join(here, kit, "dist/src/run-function-main.js"))) installed = here;
  }
  if (installed === undefined) throw new Error(`${folder}: has no ${kit}, which runs the functions: install the kit in the app (README.md, "Install the kit")`);
  const project = posix.join(app, relative(dir, installed).split(sep).join("/")).replace(/\/$/, "");

  const buildEnv: Record<string, string> = {};
  if (project !== ".") buildEnv.BP_NODE_PROJECT_PATH = project;
  const { scripts } = JSON.parse(readFileSync(join(installed, "package.json"), "utf8")) as { scripts?: Record<string, string> };
  if (scripts?.build) buildEnv.BP_NODE_RUN_SCRIPTS = "build";
  for (const e of f.buildEnv ?? []) {
    const i = e.indexOf("=");
    if (i < 1) throw new Error(`--build-env ${e}: want NAME=VALUE`);
    buildEnv[e.slice(0, i)] = e.slice(i + 1);
  }
  const spec = f.git
    ? { git: f.git, revision: f.revision ?? "", ...(f.gitSecret ? { gitSecretName: f.gitSecret } : {}) }
    : { archive: f.archive ?? "" };
  return { app, source: { spec, ...(f.whole || at === "." ? {} : { path: at }), buildEnv, kit: posix.join(project, kit) } };
}
