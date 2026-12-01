# Connected apps

Apps such as the **AI HUB browser extension** can chat with your AI Hub as
you. You connect them with a code, so you never type your password into the
app.

## Connecting an app

1. In the app, type your AI Hub's address (the one your browser uses, such
   as `192.168.1.20:8080`) and choose **Connect**. The app shows a code such
   as `BCDF-GHJK` and opens AI Hub's **Connect an app** page.
2. Sign in there if it asks, check that the page shows the same code, and
   choose **Allow**.
3. The app is connected to your account. Each person connects their own apps
   with their own account.

A code lasts ten minutes. A restart of AI Hub forgets codes still waiting; the
app then asks for a new one.

## What a connected app may do

Only what a user may: chat with the models and documents your account may
use, see and continue your own chats, read pictures and turn speech into
text. It can't change AI Hub's settings, start or stop models, or see other
people's chats, even when it is connected to an admin's account. An app
can't connect other apps.

Chats an app starts are ordinary chats on AI Hub: they appear on AI Hub's
page and in AI Hub Desktop, and replies keep going on AI Hub if the app
closes.

## Seeing and removing apps

Open `/connect` on your AI Hub (for example `http://192.168.1.20:8080/connect`)
to see the apps connected to your account, when each was connected and last
used, and **Remove** any of them. An app can also disconnect itself.

Changing your password disconnects every app connected to your account.
Removing an account removes its apps.

## For app makers

- `GET /api/hello` (no sign-in): `{"product":"AI Hub", "edition", "version",
  "api":1, "setup", "accounts", "connect"}`. `connect` is true when apps can
  be connected.
- `POST /api/auth/device` with `{"name":"My app on Mac"}` (no sign-in):
  `{"device_code", "user_code", "verification_url", "expires_in", "interval"}`.
  Show `user_code` and open `verification_url`.
- `POST /api/auth/device/token` with `{"device_code"}` every `interval`
  seconds: `{"status":"pending"}`, `"denied"`, `"expired"`, or
  `{"status":"ok", "token":"aihc_…", "user":{…}}`, once.
- Then send `Authorization: Bearer aihc_…` with the chat API (`/api/chats`,
  `/api/chats/{id}/messages`, `/api/chats/{id}/events`, `/api/instances`,
  `/api/cloud`…). Requests with the token may come from any origin (a
  browser extension's, say); requests with the page's cookie still must come
  from AI Hub's own page.
- `POST /api/auth/logout` with the token disconnects the app.

Only the token's hash is stored. Keep the token like a password.
