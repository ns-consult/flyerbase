---
title: Privacy policy
description: What flyer-base.com, the Flyerbase live demo and Flyerbase Cloud collect, why, and how to have it deleted.
type: legal
body_class: fb-landing
updated: 2027-01-01
---

This policy covers the website at `flyer-base.com` and the live demo that runs
on it, including sign-in at `id.flyer-base.com` and `auth.flyer-base.com`. The
site and demo are operated by Nick Stoddart Consulting ("we"). This policy also
covers Flyerbase Cloud, the hosted service at `built.flyer-base.com`.

Flyerbase is also open source software that you can run yourself. When someone
else runs Flyerbase, they decide what their installation collects, and this
policy does not cover it.

## The short version

- Reading the website needs no account. We count visits to our pages with a
  counter we run ourselves. It sets no cookies, and no third party gets the
  data. We set no advertising cookies and use no third-party trackers.
- If you sign in to the demo with Google, we receive your name, email address
  and profile picture from Google, and use them only to sign you in and show the
  demo working.
- We do not sell your data, share it for advertising, or use it to train AI
  models.
- You can ask us to delete your demo account at any time.

## What we collect

**When you browse the site.** Our servers keep a log of requests: the page
requested, the time, how we answered, your browser's user agent and the page you
came from. Since December 27, 2026 it leaves out your IP address. Lines written
before that may hold it until they are deleted after 30 days. We use the log to
keep the site running and to investigate abuse.

**When you sign in to the demo.** Our identity server may keep the IP address
you signed in from for as long as you stay signed in, and may log it when a
sign-in fails.

**When we count visits.** To learn which pages are read, each page on
`flyer-base.com` tells our own counter ([GoatCounter](https://www.goatcounter.com),
open source, on our own servers) its address and title, the website you came
from, and the width of your screen. The counter also takes your browser's name
from the request and, if our servers can see your IP address, the country and
the rough city it belongs to. We cut the address down to its network (the last
part is removed) before we look either up, and we do that on our own servers
with a downloaded list of places from [DB-IP](https://db-ip.com).

The counter sets no cookies and stores nothing in your browser. To avoid
counting you twice, it remembers your browser's name and the shortened address
for up to 8 hours after your last page, and then forgets them. What it keeps
are totals, such as how many visitors read a page on a day or came from a
country or a city. We cannot tell from them who you are or what you read. The
live demo and the console are not counted.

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

**When you sign your own agent in to the console.** We keep which agent and model
it is, what its machine calls itself (its host name, unless you give another
name), when it signed in and when it was last used. We use this to show you where
your agents are signed in, so that you can remove one, and show it to nobody else.
One that you removed or haven't used for 30 days is no longer listed, and its entry
is deleted the next time one of your agents signs in or renews its sign-in. All of
it goes when your account is deleted.

## When you use Flyerbase Cloud {#flyerbase-cloud}

Flyerbase Cloud is in early access.

**Your account.** You sign in with Google. Google tells us your Google account
ID, name and email address. We use them to sign you in, to show the people in
your team who is in it, and to send you email about your own apps: that you
were let in, that an app is online, or that finished work waits for your
release. We send no newsletters.

**If you ask for early access.** We also keep what you wrote about your idea,
and the people who run the service read it. You can take your request back on
the same page, which deletes it.

**What is in your apps.** What you and the users of your apps put into an app
is stored on our cluster at Google Cloud. A user of your app types an email
address and gets a sign-in link by email. The app's team decides who is let
in.

**Drafting a new app.** If you describe an app, that description is sent once
to a Gemini model at Google Cloud, which drafts the app's first pages and
roadmap.

**Email.** We send email through Resend, which receives the address and the
text of each email.

**Deleting.** Deleting an app deletes its data and its users' accounts for
good. There are no backups yet, so please don't keep anything in an app that
you couldn't lose.

## How we use it

- To sign you in and issue the Flyerbase tokens the demo displays.
- To show Flyerbase working: applying access rules to your requests and
  recording them in the demo's event log.
- To see how many people visit the website, what they read and how they found
  it.
- To keep the service secure and fix problems.

We do not use it for advertising or profiling.

## Google user data

Our use of information received from Google APIs follows the
[Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy),
including its Limited Use requirements. We use Google user data only to provide
sign-in for the demo and for Flyerbase Cloud, and for the team lists and emails
described above. We do not transfer it to others except as needed to run the
demo and Flyerbase Cloud (our hosting provider, and our email provider for the
emails described above), to comply with the law, or as part of a merger or sale
with notice to you. We do not use it for advertising, and no
person reads it unless you ask us for help, it is needed for security, or the
law requires it.

## Who we share it with

- **Google Cloud**, which hosts the site and the demo cluster.
- **Google**, when you choose to sign in with Google.
- **Resend**, which delivers the emails Flyerbase Cloud sends.
- Authorities, when the law requires it.

Nobody else. We do not sell personal data.

## How long we keep it

This is a demo, not a production service. Demo accounts and demo data may be
reset or deleted at any time without notice, and we delete an account on
request. Request logs are kept for 30 days, for operations and
security. Visit totals contain no personal data, and we keep them for as long as
we run the site.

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
