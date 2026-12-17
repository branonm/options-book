# Google OAuth client and consent screen

Terraform does not create these. They are made by hand in the Google Cloud console, once, in the
project that runs the server. Everything below uses placeholders: `<PROJECT_ID>`, `<CLIENT_ID>`,
`<OWNER_EMAIL>`. Real values live in the gitignored `infra/gcp/terraform.tfvars`, kept in the
private state bucket (`infra/gcp/tfvars.sh`), and in Claude's connector settings. Never commit them.

## What the server checks

`internal/gauth/google.go` asks Google's tokeninfo endpoint about each bearer token and accepts it
only if:

- its `aud` or `azp` equals `OAUTH_CLIENT_ID` (the Terraform variable `oauth_client_id`), and
- its email is verified and equals `ALLOWED_EMAIL` (the variable `allowed_email`).

The server uses the client **ID** only. It never sees the client secret; only Claude's connector
settings need it.

## Create it

1. **Project.** Use the project that runs the Cloud Run service (`<PROJECT_ID>`). The number before the
   first `-` in a client ID is the number of the project that owns it. A client in another project is
   deleted with that project, and the server then rejects every sign-in (see Failures).
2. **Audience.** In Google Auth Platform > Audience, set the user type to **External**.
   **Internal** only admits accounts inside a Google Workspace organization, so a personal account
   gets `Error 403: org_internal`.
3. **Publishing status.** Publish the app (status **In production**). In **Testing**, only listed test
   users can sign in, and Google expires refresh tokens after 7 days, so the connector asks for a new
   sign-in about weekly. Only the basic sign-in scopes (`openid`, `email`, `profile`) are used, which
   need no Google verification.
4. **Branding.** Fill in the app name, the support email and the developer contact email. Google also
   requires a home page URL and a privacy policy URL before it lets an External app be published, so
   do this step before publishing. This project's policy is [PRIVACY.md](../PRIVACY.md); it covers the
   maintainer's server only, so a copy you run needs its own. Leave the logo blank unless you want
   Google's brand verification.
5. **Client.** In Google Auth Platform > Clients, create a **Web application** client with the
   authorized redirect URIs:
   - `https://claude.ai/api/mcp/auth_callback`
   - `https://claude.com/api/mcp/auth_callback`

   Anthropic's connector documentation gives the first and says it may move to the second; check its
   current text before relying on either.
6. **Secret.** Google shows the client secret once. Put it in a password manager. Do not paste it into
   a chat, a file in this repo or a terminal log.

## Wire it in

1. `export TF_STATE_BUCKET=<state bucket>` and run `infra/gcp/tfvars.sh pull`.
2. Set `oauth_client_id = "<CLIENT_ID>"` in `infra/gcp/terraform.tfvars`.
3. In `infra/gcp`, after `terraform init` with the backend config shown in `main.tf`, run
   `terraform plan -var "image=<the image now running>"`. **Always pass `image`**: its default is
   Google's `hello` placeholder, so leaving it out replaces the live server. The plan should change
   only `OAUTH_CLIENT_ID` on the Cloud Run service; if it shows anything else, above all Cloud SQL or a
   bucket, stop.
4. Apply with the same `-var`, then run `infra/gcp/tfvars.sh push`.
5. In Claude's connector settings, enter `<CLIENT_ID>` and the secret, and the server URL, which is the
   Terraform output `mcp_url` (it ends in `/mcp`, with no trailing character). Sign in.

## Failures

| What you see | Cause and fix |
|---|---|
| Google: `Error 401: deleted_client` | The client, or the project that owned it, was deleted. Compare the client ID's leading number with `gcloud projects list`. A project in `DELETE_REQUESTED` can be restored for 30 days, but its clients can keep failing for a day or more afterwards; creating a new client in the live project is the dependable fix. |
| Google: `Error 403: org_internal` | The audience is **Internal**. Set it to **External**. |
| Server logs `401` on `POST /mcp` but no `auth refused` line | No token was sent: the connector has not finished signing in, or holds a stale client. Re-add the connector. |
| Server logs `auth refused: token was issued to another client` | The connector's client ID differs from `OAUTH_CLIENT_ID`. Make them the same. |
| Server logs `auth refused: tokeninfo: HTTP 400` | Google's tokeninfo endpoint refused the token. The cause is not recorded here (one such line was seen once and not investigated); sign in again, and look at it if it repeats. |
| `404` on `/mcp.` or `/mcp,` | A stray character at the end of the connector URL. |

The server writes `auth refused: …` to the Cloud Run log whenever it receives a token and rejects it.
