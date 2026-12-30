// Users of Firebase Authentication as a file for `flyerbase users import`. The
// CLI's `firebase auth:export` has no OIDC and SAML accounts in its file, and
// these people would come as somebody new through the new identity provider.
import type { ListUsersResult, UserRecord } from "firebase-admin/auth";

/** The part of the Admin SDK's Auth that lists users. */
export interface UserLister {
  listUsers(maxResults?: number, pageToken?: string): Promise<ListUsersResult>;
}

/** A user as `firebase auth:export --format=json` has them, with every provider. */
export function exportedUser(u: UserRecord): Record<string, unknown> {
  return {
    localId: u.uid,
    email: u.email,
    emailVerified: u.emailVerified,
    displayName: u.displayName,
    photoUrl: u.photoURL,
    phoneNumber: u.phoneNumber,
    disabled: u.disabled,
    createdAt: ms(u.metadata.creationTime),
    lastSignedInAt: ms(u.metadata.lastSignInTime),
    passwordHash: u.passwordHash,
    salt: u.passwordSalt,
    customAttributes: u.customClaims && Object.keys(u.customClaims).length > 0 ? JSON.stringify(u.customClaims) : undefined,
    providerUserInfo: u.providerData.map((p) => ({
      providerId: p.providerId, rawId: p.uid, email: p.email, displayName: p.displayName, photoUrl: p.photoURL,
    })),
  };
}

function ms(time: string | null | undefined): string | undefined {
  const t = Date.parse(time ?? "");
  return Number.isNaN(t) ? undefined : String(t);
}

/** Writes every user and returns how many there are. */
export async function exportUsers(auth: UserLister, write: (text: string) => Promise<void> | void): Promise<number> {
  let n = 0;
  let page: string | undefined;
  await write('{"users": [');
  do {
    const res = await auth.listUsers(1000, page);
    for (const u of res.users) await write((n++ === 0 ? "\n" : ",\n") + JSON.stringify(exportedUser(u)));
    page = res.pageToken;
  } while (page);
  await write("\n]}\n");
  return n;
}
