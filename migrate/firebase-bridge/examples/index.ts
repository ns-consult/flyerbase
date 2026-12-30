// The forward bridge, as deployed in a Firebase functions codebase: one
// trigger for each collection that should move to Flyerbase.
import { Flyerbase } from "@flyerbase/web";
import { Timestamp, getFirestore } from "firebase-admin/firestore";
import { getStorage } from "firebase-admin/storage";
import { Mirror, StorageClient, StorageMirror, firestoreGroupSource, googleWorkloadToken } from "@flyerbase/firebase-bridge";
import { mirrorCollections, mirrorObjects } from "@flyerbase/firebase-bridge/functions";

const token = googleWorkloadToken({ authUrl: process.env.FLYERBASE_AUTH_URL!, audience: "flyerbase-auth" });
const db = () => new Flyerbase({ url: process.env.FLYERBASE_URL!, token });

const newMirror = () =>
  new Mirror({
    db: db(),
    // The reverse bridge writes to Firestore as this account; don't send its writes back.
    ignoreOrigins: [`service_account:${process.env.REVERSE_BRIDGE_SA}`],
  });

// Documents written in one Firestore transaction (the seam records a
// _mirror_txn manifest for each) are applied in one Flyerbase transaction.
const groups = () => firestoreGroupSource(getFirestore(), (d) => Timestamp.fromDate(d));

// The functions are mirror-posts and mirror-posts_comments. mirrorDatabase does it
// with one function for the whole database.
const collections = ["posts", "posts/{post}/comments"];
export const mirror = mirrorCollections(collections, { mirror: newMirror, groups });

// Cloud Storage: the default bucket into the Flyerbase bucket "uploads".
// Needs firebase-admin initialized (initializeApp()) in the codebase.
const objects = mirrorObjects({
  mirror: () =>
    new StorageMirror({
      db: db(),
      storage: new StorageClient({ url: process.env.FLYERBASE_STORAGE_URL!, token }),
      source: getStorage().bucket(),
      bucket: "uploads",
      metadata: { keys: ["workflow"] }, // custom metadata the app needs
    }),
});
export const mirrorUploads = objects.finalized;
export const mirrorUploadDeletes = objects.deleted;
export const mirrorUploadMetadata = objects.metadataUpdated;
