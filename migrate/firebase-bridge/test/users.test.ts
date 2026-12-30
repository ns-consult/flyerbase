import { test } from "node:test";
import assert from "node:assert/strict";
import type { ListUsersResult, UserRecord } from "firebase-admin/auth";
import { exportUsers } from "../src/users.js";

const user = (uid: string, rest: object = {}) =>
  ({ uid, emailVerified: false, disabled: false, metadata: { creationTime: "Tue, 14 Nov 2023 22:13:20 GMT" }, providerData: [], ...rest }) as unknown as UserRecord;

test("every page of users, with the providers that the Firebase CLI leaves out", async () => {
  const pages: Record<string, ListUsersResult> = {
    "": {
      users: [
        user("sml", {
          email: "cy@acme.example", emailVerified: true, customClaims: { roles: ["editor"] },
          providerData: [{ providerId: "saml.acme", uid: "cy@acme" }, { providerId: "oidc.corp", uid: "77" }],
        }),
        user("tel", { phoneNumber: "+15550100", disabled: true, providerData: [{ providerId: "phone", uid: "+15550100" }] }),
      ],
      pageToken: "2",
    },
    "2": { users: [user("pwd", { email: "bo@example.com", passwordHash: "aA==", passwordSalt: "cw==", customClaims: {}, providerData: [{ providerId: "password", uid: "bo@example.com" }] })] },
  };
  let text = "";
  assert.equal(await exportUsers({ listUsers: async (_, token) => pages[token ?? ""]! }, (t) => void (text += t)), 3);
  const createdAt = "1700000000000";
  assert.deepEqual(JSON.parse(text), {
    users: [
      {
        localId: "sml", email: "cy@acme.example", emailVerified: true, disabled: false, createdAt, customAttributes: '{"roles":["editor"]}',
        providerUserInfo: [{ providerId: "saml.acme", rawId: "cy@acme" }, { providerId: "oidc.corp", rawId: "77" }],
      },
      { localId: "tel", emailVerified: false, phoneNumber: "+15550100", disabled: true, createdAt, providerUserInfo: [{ providerId: "phone", rawId: "+15550100" }] },
      {
        localId: "pwd", email: "bo@example.com", emailVerified: false, disabled: false, createdAt, passwordHash: "aA==", salt: "cw==",
        providerUserInfo: [{ providerId: "password", rawId: "bo@example.com" }],
      },
    ],
  });
});

test("nobody, and a page that can't be read", async () => {
  let text = "";
  assert.equal(await exportUsers({ listUsers: async () => ({ users: [] }) }, (t) => void (text += t)), 0);
  assert.deepEqual(JSON.parse(text), { users: [] });
  await assert.rejects(exportUsers({ listUsers: async () => Promise.reject(new Error("no")) }, () => {}), /no/);
});
