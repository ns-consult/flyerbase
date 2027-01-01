// The parameters that an app declares with defineString, defineInt and the like.
// Firebase's CLI settles them at a deploy: a value from .env, else the default,
// else it asks. Without that, .value() is "", 0 or false and says nothing.

import { createRequire } from "node:module";

export interface Param {
  name: string;
  /** As in the environment. Without one the app has neither a value nor a default. */
  value?: string;
}

interface Declared {
  name: string;
  options?: { default?: unknown };
  constructor: { type?: string };
}

/**
 * Gives each parameter that isn't in the environment its default there, and
 * returns them all but the secrets, in the order of the code.
 * file is the app's module, which has to be loaded already.
 */
export function settleParams(file: string, env: NodeJS.ProcessEnv = process.env): Param[] {
  return declaredBy(file)
    .filter((p) => p.constructor.type !== "secret")
    .map(({ name, options }) => {
      if (env[name] !== undefined) return { name, value: env[name] };
      let value = options?.default;
      // It can be made of other parameters, or of the project's ID, which not every environment tells.
      try {
        if (typeof value === "object" && value !== null && "value" in value) value = (value as { value(): unknown }).value();
      } catch {
        value = undefined;
      }
      if (value === undefined || value === null) return { name };
      env[name] = Array.isArray(value) ? JSON.stringify(value) : String(value);
      return { name, value: env[name] };
    });
}

/** firebase-functions keeps them in a list, which the app's own copy of it has. */
function declaredBy(file: string): Declared[] {
  for (const name of ["firebase-functions/params", "firebase-functions/v2/params"]) {
    try {
      const { declaredParams } = createRequire(file)(name) as { declaredParams?: Declared[] };
      if (Array.isArray(declaredParams)) return declaredParams;
    } catch {
      // Version 3 has another name for it, and an app needn't have it at all.
    }
  }
  return [];
}
