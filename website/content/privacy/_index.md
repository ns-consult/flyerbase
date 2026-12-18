---
title: Privacy policy
description: What flyer-base.com and the Flyerbase live demo collect, why, and how to have it deleted.
type: legal
body_class: fb-landing
updated: 2026-12-18
---

This policy covers the website at `flyer-base.com` and the live demo that runs
on it, including sign-in at `id.flyer-base.com` and `auth.flyer-base.com`. The
site and demo are operated by Nick Stoddart Consulting ("we").

Flyerbase is also open source software that you can run yourself. When someone
else runs Flyerbase, they decide what their installation collects, and this
policy does not cover it.

## The short version

- Reading the website needs no account. We set no advertising or analytics
  cookies and use no third-party trackers.
- If you sign in to the demo with Google, we receive your name, email address
  and profile picture from Google, and use them only to sign you in and show the
  demo working.
- We do not sell your data, share it for advertising, or use it to train AI
  models.
- You can ask us to delete your demo account at any time.

## What we collect

**When you browse the site.** Our servers and hosting provider keep standard
request logs: IP address, browser user agent, the page requested and the time.
We use them to keep the site running and to investigate abuse.

**When you sign in with Google.** We ask Google for the `openid`, `email` and
`profile` scopes. Google then tells us your Google account ID, name, email
address, whether the email is verified, and your profile picture address. Our
identity server (Keycloak) stores these in a demo account so it can recognise
you next time. We do not receive your Google password, and we do not ask for
access to your Gmail, Calendar, Drive, contacts or any other Google data. We do
not store Google access or refresh tokens.

**When you sign in anonymously.** We create a random user ID with no personal
details attached.

**When you use the demo.** Sign-in tokens are kept in your browser's session
storage for that tab and are gone when you close it. Anything you create in the
demo, such as test documents or uploaded files, is stored on our demo cluster
together with your demo user ID. Please do not put sensitive or confidential
information into the demo.

## How we use it

- To sign you in and issue the Flyerbase tokens the demo displays.
- To show Flyerbase working: applying access rules to your requests and
  recording them in the demo's event log.
- To keep the service secure and fix problems.

We do not use it for advertising or profiling.

## Google user data

Our use of information received from Google APIs follows the
[Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy),
including its Limited Use requirements. We use Google user data only to provide
sign-in for the demo. We do not transfer it to others except as needed to run
the demo (our hosting provider), to comply with the law, or as part of a
merger or sale with notice to you. We do not use it for advertising, and no
person reads it unless you ask us for help, it is needed for security, or the
law requires it.

## Who we share it with

- **Google Cloud**, which hosts the site and the demo cluster.
- **Google**, when you choose to sign in with Google.
- Authorities, when the law requires it.

Nobody else. We do not sell personal data.

## How long we keep it

This is a demo, not a production service. Demo accounts and demo data may be
reset or deleted at any time without notice, and we delete an account on
request. Request logs are kept for a limited period for operations and
security.

## Your choices

- You can use the demo anonymously instead of with Google.
- You can remove the demo's access to your Google account at any time at
  [myaccount.google.com/permissions](https://myaccount.google.com/permissions).
- You can ask for a copy of your demo account data, a correction, or deletion.
  Depending on where you live, you may have further rights under laws such as
  the GDPR or the CCPA, and you can complain to your local data protection
  authority.

## Children

The site and demo are meant for software developers and are not directed at
children under 13. We do not knowingly collect data from them.

## Security

All traffic uses HTTPS, tokens are short-lived, and access to the demo cluster
is restricted. No service is perfectly secure, which is one more reason to keep
sensitive data out of a demo.

## Changes

If this policy changes, we will update this page and the date at the top.

## Contact

For privacy questions or a deletion request, contact Nick Stoddart Consulting
through [nickstoddart.com](https://nickstoddart.com).
