// The forward bridge, as deployed in a Firebase functions codebase: one
// trigger per collection group that should move to Flyerbase.
import { Flyerbase } from "@flyerbase/web";
import { getStorage } from "firebase-admin/storage";
import { Mirror, StorageClient, StorageMirror, googleWorkloadToken } from "@flyerbase/firebase-bridge";
import { mirrorDocuments, mirrorObjects } from "@flyerbase/firebase-bridge/functions";

const token = googleWorkloadToken({ authUrl: process.env.FLYERBASE_AUTH_URL!, audience: "flyerbase-auth" });
const db = () => new Flyerbase({ url: process.env.FLYERBASE_URL!, token });

const mirror = () =>
  new Mirror({
    db: db(),
    // The reverse bridge writes to Firestore as this account; don't send its writes back.
    ignoreOrigins: [`service_account:${process.env.REVERSE_BRIDGE_SA}`],
  });

export const mirrorPosts = mirrorDocuments("posts/{id}", { mirror });
export const mirrorComments = mirrorDocuments("posts/{post}/comments/{id}", { mirror });

// Cloud Storage: the default bucket into the Flyerbase bucket "uploads".
// Needs firebase-admin initialized (initializeApp()) in the codebase.
const objects = mirrorObjects({
  mirror: () =>
    new StorageMirror({
      db: db(),
      storage: new StorageClient({ url: process.env.FLYERBASE_STORAGE_URL!, token }),
      source: getStorage().bucket(),
      bucket: "uploads",
    }),
});
export const mirrorUploads = objects.finalized;
export const mirrorUploadDeletes = objects.deleted;
