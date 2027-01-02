# Telegram sign-in for the PDS

People with an account on `pds.atrin.dev` sign in with their handle and a
one-time code from the platform's Telegram bot. They never set a password.

Status: on. No account is linked by itself; see "Accounts".

## How it works

1. An app sends the person to the PDS as in any atproto OAuth sign-in.
2. If that browser has no usable session, the PDS shows a form for the handle
   in place of its password form.
3. The PDS asks the gateway for a code. The gateway sends it to the Telegram
   user linked to the account's DID.
4. The person types the code. The gateway checks it and answers with the DID.
5. The PDS records a normal device session. Its own consent page and token
   endpoint do the rest.

The module must also leave `com.atproto.sync.subscribeRepos` alone, the
WebSocket through which Bluesky gets every post. Nothing on the sign-in page
shows it when that breaks, so the end-to-end test opens it.

A browser that is signed in is not asked again for 7 days (the PDS's own
limit), so a second app in the same browser goes straight to consent. An app
that sends `prompt=login` gets a new code each time.

| Part | Where | Holds |
|---|---|---|
| Sign-in page and session | `pds/telegram-login.mjs`, loaded into the PDS | nothing |
| Links, codes, limits | gateway, `internal/server/pds.go` | links in SQLite; codes in memory, hashed |
| Account setup | `ap pds user`, `cli/internal/ap/pds.go` | nothing; reads the PDS admin password on the owner's machine |

## Why it runs inside the PDS

Checked in the source of the pinned image (`sha256:3d8625e1…`, distribution
0.4.7001, `@atproto/pds` 0.7.1, `@atproto/oauth-provider` 0.30.0):

- **An external authorization server does not fit.** The PDS either is the
  authorization server or runs behind an "entryway". Entryway mode removes the
  local OAuth provider and forwards session and app password calls to a service
  we would have to write. Existing sessions would not carry over.
- **The email code cannot stand alone.** `AccountManager.login` checks the
  password before it looks at a code.
- **A proxy in front cannot do it.** Only the PDS can create device sessions.

The image's `index.ts` calls `PDS.run`, which has an `onCreated` hook with the
live PDS. The module is preloaded with `--import` and uses that hook, so the
upstream files stay as shipped. Our image adds the module to the release;
`pds/README.md` covers building, patching and upgrading it.

The parts it touches are not a public API. It refuses to start on any
`@atproto/pds` version but the tested one. Run `pds/test/run.sh` before
you change the image digest.

## Accounts

```sh
ap pds user create alice --email alice@example.org --telegram-id 123456789
ap pds user link bob.pds.atrin.dev --telegram-id 123456789   # existing account
ap pds user unlink alice
ap pds user list
```

All four need the owner's admin key; a viewer may list. `create` prints a
`t.me` link. The account is created only after the named Telegram user opens
the link in a private chat with the bot, because a new account is a permanent
public record. If someone else opens it, the bot refuses and tells them their
own numeric ID, which is also a way for a person to find it. The link works
once, for 24 hours. If `create` stops halfway, run it again.

`link` only takes the handle that the account itself has: anyone can point a
domain of theirs at someone else's account. `unlink` also takes a DID, and finds
an account whose handle has changed since. `ap pds user list` shows the handle
each link was made under.

The PDS requires a password and an email address. `create` sets a random
password and shows it to nobody.

The name also goes into the addresses of the person's apps ("Names" in
`docs/pages-api.md`) and stays there for good, so choose it with them.

Opening the link gives no other access to the bot. Who may write to an agent or
have apps is a separate list (`docs/inbox.md`), and being on that list does not
link an account here.

## Protections

- **Single use, short life.** 8 digits, 5 minutes, 5 attempts.
- **Bound to the request.** A code works only in the browser and for the OAuth
  request that asked. Someone else's sign-in attempt does not cancel yours.
- **Limits.** One code per 20 seconds and 5 per hour for each account, on top
  of the PDS's own per-IP sign-in limits.
- **No traces.** Codes skip the message queue, so they are not in SQLite or the
  panel. They are not logged. The bot deletes each code message once it is
  used, expired or the gateway stops. If the gateway crashes, a dead code can
  stay in the chat.
- **Narrow identity.** `AP_PDS_LOGIN_IDENTITY` may call the two login endpoints
  and no other authenticated route. No one else may call them, admin included.
- **No hints.** An account without a link gets the same answer as one with it.

## Limits to know about

- **Telegram becomes the only factor.** Whoever controls the Telegram account
  controls the PDS account. People should turn on Telegram's two-step
  verification.
- **It does not stop phishing.** A fake site can start a real sign-in and ask
  the person for the code. The message names the app and warns about this.
  Passkeys would prevent it.
- **Anyone can use up an account's 5 codes an hour**, which locks that person
  out of new sign-ins while it lasts. Existing sessions are not affected.
- **The gateway is trusted.** Someone who takes it over can sign in as any
  linked account.
- **Old passwords still work.** Linking an existing account adds Telegram and
  leaves its password valid.
- **With SMTP, email is a second way in.** Whoever reads an account's email can
  set a password on it. See "Email as the fallback".

## Compatibility

| Client or action | Works without a password? |
|---|---|
| OAuth apps | Yes |
| Sessions from before | Yes, OAuth and legacy, untouched |
| Apps that ask for handle and password (`createSession`) | **No** |
| Creating an app password | **No.** The PDS refuses OAuth sessions there |
| "Another account" in the account picker, without a handle from the app | **No**, it opens the password form. Apps that send the handle get the code form |
| Deleting the account on the account page | **No**, it asks for the password. The owner can delete it |
| Sign-up on the page | Hidden behind "Use a password instead"; accounts are by invitation anyway |

A stopgap for one legacy client: the owner sets a temporary password with
`com.atproto.admin.updateAccountPassword`, the person creates an app password
with it, and the owner replaces the password with a random one. The app
password keeps working. Both changes sign the account out of legacy apps, not
of OAuth apps.

`createSession` could support codes too: it can answer
`AuthFactorTokenRequired`, and clients then ask for a code. That protocol has
nothing to tie the code to one client, so it is weaker, and it is not built.

## Email as the fallback

Telegram is the way in. Email can be the way back for someone who lost it: on
the form, "Use a password instead" and then the PDS's own "Forgot password".
That sets a password, which stays valid next to Telegram until it is changed.

The PDS does not have this yet. SMTP is set up for the gateway only. To turn
it on:

1. Add two values to `infra/atproto/pds.enc.yaml` with `sops`:
   `PDS_EMAIL_SMTP_URL` (`smtps://user:password@host:465`, or `smtp://…:587`;
   escape special characters in the password) and `PDS_EMAIL_FROM_ADDRESS`, an
   address at `atrin.dev`. A separate SMTP password for the PDS can be revoked
   without breaking the gateway's mail.
2. The component in `pds/` already allows ports 465 and 587 out. The `atproto`
   network policy alone blocks them.
3. Restart the PDS and reset the password of a test account.

Before that, check that the email address of every account is right: from then
on it can open the account.

## Lost or stolen Telegram

With SMTP, the person can get in by email and only needs steps 1 and 3 to get
codes again. For a stolen Telegram account, or without SMTP:


1. `ap pds user unlink alice`. Codes stop at once, including one just sent.
2. Check who is asking through another channel. This step is the real
   protection: the owner can hand the account to any Telegram user.
3. `ap pds user link alice --telegram-id <new id>`.

Unlinking ends no sessions. The person can end theirs on the account page after
signing in again. For a stolen account, the owner can take it down and restore
it with `com.atproto.admin.updateSubjectStatus`, which deletes its OAuth and
legacy tokens. That is publicly visible for a moment, and a browser that was
signed in can still approve apps for up to 7 days unless it is removed on the
account page.

If the gateway or Telegram is down, nobody can start a new passwordless
sign-in. Everyone who is signed in continues.

## Rollout

Each step can be undone on its own.

1. Commit `infra/atproto/` as it is, so that there is a known state to go back
   to. Back up the PDS volume.
2. Release the gateway with this code and no new settings. It adds one empty
   table. An older gateway still runs on the new database.
3. Set `AP_PDS_LOGIN_IDENTITY=sa:atproto:pds` in
   `infra/apps/gateway/deployment.yaml`.
4. Release `ap`. Link a test account: `ap pds user link <handle> --telegram-id`.
5. After the image build on `main`, make the new GHCR package
   `silkroad-pds` public, as for the other images. Set `newTag` in `pds/kustomization.yaml` to
   that commit. Add `components: [../../pds]` to `infra/atproto/kustomization.yaml`.
   The PDS restarts once. It gets our image, a ServiceAccount, a gateway token
   and network rules to the gateway and to mail servers.
6. On `pds.atrin.dev`, sign in to a real app with a code, on a computer and on
   an iPhone. Check that an existing session still works, and that the network
   can still follow the PDS. This must print `101`:

   ```sh
   curl -sN -m 5 --http1.1 -o /dev/null -w '%{http_code}\n' -H 'Connection: Upgrade' \
     -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: c2lsa3JvYWQtdGVzdC0wMQ==' \
     https://pds.atrin.dev/xrpc/com.atproto.sync.subscribeRepos
   ```
7. Create the first passwordless account.

Do not undo step 1 by reverting it. Flux would stop managing the PDS and the
knot, and leave them running (`deletionPolicy` in
`infra/clusters/main/atproto.yaml`). Taking a single file out of
`infra/atproto/kustomization.yaml` does delete what is in it, except volumes.

To go back from the sign-in, remove the line from step 5. Sessions stay valid, and password
accounts get their form back. Passwordless accounts then need the module back,
or a password set by the owner, for their next sign-in.

## Gateway API

Admin, except as noted:

- `GET /v1/pds/users` (also viewer): `{"users": [{"handle", "did"?,
  "telegram_user_id", "status", "verified_at"?, "link_expires_at"?}]}`.
  `status` is `pending` (link not opened), `verified` (no account yet) or
  `active`.
- `POST /v1/pds/users` `{"handle", "telegram_user_id", "did"?}`: `201` with
  `link`, shown once. Again while pending: a new link, and the old one stops
  working. `409` if the handle or DID is linked.
- `PUT /v1/pds/users/{handle}/did` `{"did"}`: completes a `verified` one.
- `DELETE /v1/pds/users/{handle}`: `204`.

Only `AP_PDS_LOGIN_IDENTITY`:

- `POST /v1/pds/login/start` `{"did", "binding", "app"?}`: `{"challenge",
  "expires_in"}`, or `429 throttled` with `Retry-After`. `binding` is 64 hex
  digits that `verify` must repeat.
- `POST /v1/pds/login/verify` `{"challenge", "binding", "code"}`: `{"did"}`, or
  `422 invalid_code`.

Without `AP_PDS_LOGIN_IDENTITY`, making a link is `400 pds_login_unavailable`.
Metric: `ap_gateway_pds_logins_total{result}`.

## Tests

```sh
(cd gateway && go test ./...)
(cd cli && go test ./...)
pds/test/run.sh    # needs Docker and the PDS image
```

`run.sh` builds our image and starts it with the settings from
`infra/atproto/pds.yaml`, the real gateway and the real `ap`, next to a fake
Telegram, a fake PLC directory and a fake mail server. The container has no network.
