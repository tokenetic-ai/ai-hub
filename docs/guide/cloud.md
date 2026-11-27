# Cloud models

For questions your own computer can't handle well, a chat can use large
models from the **[Tokenetic AI Cloud](https://app.tokenetic.ai/)**, next to
the models on your own server. An admin sets one API key for the whole
server and chooses which family members may use which models, with a token
limit for each person and one for the server. Chats on your own models
never leave your machine. (The cloud is an OpenAI-compatible API that
follows OpenRouter's.)

## Connect

1. Sign up at **[app.tokenetic.ai](https://app.tokenetic.ai/)**.
2. Create an API key in your Tokenetic account. You can give the key its own
   spending limit there; AI Hub's budget below is a second line.
3. In AI Hub, the cloud button in the top bar (next to the API address) opens
   the cloud's panel, which walks through these steps with a link to
   app.tokenetic.ai. Paste the key and press **Connect**.

The key is checked against the cloud's model list first: a key the cloud
refuses, or that can't be checked, isn't stored. It is kept on the server and
never shown again; if the cloud later refuses it, the panel says so, with a
link to make a new one.

Once connected, the chat's model list has a group **Cloud**; cloud models and
their replies are marked with a cloud. A cloud model works like a local one:
streamed replies saved as they come, thinking, images for models that read
them (others get the image reader's description), tools, Docs projects, a
title for a new chat.

What a chat on a cloud model sends to the cloud: its messages, the text of
attached files, tool results and, in a Docs project, the sources or passages
it is answered with. Chats on local models never leave the server, and
nothing is sent to the cloud only to be counted: a project's token counts for
a cloud model are estimates made here. Summaries and passage descriptions of
Docs sources are always written by local models.

## Who may use it

| | Admin | User with access | Other users |
|---|---|---|---|
| The cloud button | always | yes | no |
| Models | every model of the key | the ones switched on under "Models for users" | none |
| Own limit | none | tokens per day, week or month | |
| The server's budget | applies | applies | |

- After Connect only admins can use the cloud. In the panel, **Accounts**
  turns it on per account, with that account's limit.
- **Models for users** picks which cloud models those accounts may use. A
  model that is new in the cloud starts off.
- A chat keeps its cloud model when access is taken away; sending then
  answers why.

## Budgets

- A limit is in **tokens**: what was sent plus what came back, as the cloud
  reports it, over all cloud models together. Every request counts: each
  round of a reply that calls tools, the chat's title, a project chat's
  query plan.
- Periods are calendar ones in the server's time: a day, a week from Monday,
  a month. 0 means no limit.
- A limit is checked before a reply starts and before each further request
  of it. When it is used up nothing is sent, and the reply says when the
  limit starts again; local models still work.
- A reply that is running finishes. To bound it, its `max_tokens` is lowered
  to what is left (never under 256), so a reply can go over a limit by its
  input only.
- An answer that was cut, or failed without the cloud's usage figures, is
  counted with an estimate.
- Set limits on the key in your Tokenetic account too: this budget is the
  second line, not the only one.

`GET /api/cloud/usage?period=day|week|month` (admins) lists what each account
used of each model. Usage is kept 400 days.

## Config

The key, the accounts' access and the budgets are set in the panel and kept
in `chats.db` (never in `config.yaml`, which can be exported). Where chats go
is set in Settings, System (with **Advanced** on), or in the file; changing
the address asks for the admin's password again:

```yaml
cloud:
  enabled: true                             # false hides the cloud everywhere
  base_url: https://api.tokenetic.ai/v1     # https, ending in /v1
  max_concurrent: 4                         # cloud requests in flight
```

All three are optional; without the section the cloud button is shown and
nothing leaves the machine until an admin connects a key. Requests to the
cloud ignore environment proxies and never follow a redirect, so the key goes
only to `base_url`.

Any server with OpenRouter's API works as `base_url` (OpenRouter itself:
`https://openrouter.ai/api/v1`); the panel's texts name Tokenetic.

## What it doesn't do

- Cloud models aren't offered on `/v1`: API clients reach only local models.
- No images, speech or embeddings from the cloud.
- A limit is in tokens, not money. The cloud's own prices and balance are in
  your Tokenetic account.
- When the cloud refuses a request the reply says why in a fixed sentence
  (out of credit, key not accepted, busy, context too long); the cloud's own
  error text is written to the server's log.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
