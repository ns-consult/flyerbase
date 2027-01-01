// The Firebase config that an app finds in its environment.

import { readFileSync } from "node:fs";
import { join } from "node:path";

/** The bucket of a file function that names none, in an app that has no default one. */
export const noBucket = "no-default-bucket";

/** The config that firebase-functions works out for a project if there is none. Its versions before 4 do so only while they are loaded. */
export const configOfProject = (project: string): string => JSON.stringify({ projectId: project, storageBucket: `${project}.appspot.com` });

/**
 * What FIREBASE_CONFIG has to be while the app is loaded, if not what it is.
 * A file function that names no bucket throws while it is made if
 * firebase-functions finds no default one, though none is ever compared.
 */
export function configWithBucket(env: NodeJS.ProcessEnv): string | undefined {
  let config: Record<string, unknown> = {};
  let given = env.FIREBASE_CONFIG;
  if (given) {
    try {
      if (!given.startsWith("{")) given = readFileSync(join(env.PWD ?? "", given), "utf8"); // as firebase-functions does
      config = JSON.parse(given) as Record<string, unknown>;
    } catch {
      return undefined; // firebase-functions says what is wrong with it
    }
  } else if (env.GCLOUD_PROJECT) {
    return undefined; // it takes the project's then
  }
  return config.storageBucket ? undefined : JSON.stringify({ ...config, storageBucket: noBucket });
}
