# Privacy policy

Effective 2026-12-17.

This policy covers the Options Book server run by the maintainer of this repository, which uses
Sign in with Google. It is a private, single-user service: only the maintainer's own Google account
is accepted. If you run your own copy of this software, you are responsible for your copy and this
policy does not cover it.

## What the server receives

When someone signs in, the server receives a Google access token. It asks Google which app and which
account the token belongs to, and receives the account's email address and whether that address is
verified. It requests only the `openid` and `email` scopes. It does not request access to Gmail,
Drive, Calendar, contacts or any other Google data.

## How it is used

The email address is used for one purpose: deciding whether the account is allowed in. Every account
other than the maintainer's is refused and can't see any data.

## What is kept

- **Email address:** for the allowed account, held in the server's memory until the token expires or
  the server restarts. It is not written to the server's database. A refused account's address is not
  kept.
- **Access token:** not stored. A one-way hash of it is held in memory for the same period.
- **Logs:** the reason a sign-in was refused, without the email address. The hosting provider, Google
  Cloud, also keeps standard request logs, which can include an IP address and the time of the request.

## Sharing

Google user data is not sold, used for advertising or used to train AI models. It is not shared with
anyone. The token is sent back to Google to be checked, and the server runs on Google Cloud.

## Removing access

You can remove the app's access at any time from your Google Account, under third-party connections:
<https://myaccount.google.com/connections>.

## Questions and changes

Open an issue at <https://github.com/branonm/options-book/issues>, without including personal
information, since issues are public. Changes to this policy appear in this file's history.
