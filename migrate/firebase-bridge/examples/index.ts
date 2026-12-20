// The forward bridge, as deployed in a Firebase functions codebase: one
// trigger per collection group that should move to Flyerbase.
import { Flyerbase } from "@flyerbase/web";
import { Mirror, googleWorkloadToken } from "@flyerbase/firebase-bridge";
import { mirrorDocuments } from "@flyerbase/firebase-bridge/functions";

const mirror = () =>
  new Mirror({
    db: new Flyerbase({
      url: process.env.FLYERBASE_URL!,
      token: googleWorkloadToken({ authUrl: process.env.FLYERBASE_AUTH_URL!, audience: "flyerbase-auth" }),
    }),
    // The reverse bridge writes to Firestore as this account; don't send its writes back.
    ignoreOrigins: [`service_account:${process.env.REVERSE_BRIDGE_SA}`],
  });

export const mirrorPosts = mirrorDocuments("posts/{id}", { mirror });
export const mirrorComments = mirrorDocuments("posts/{post}/comments/{id}", { mirror });
