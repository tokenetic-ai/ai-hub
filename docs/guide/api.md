# OpenAI-compatible API

Use the AI on your AI Hub from other apps and tools, as if it were OpenAI.
This page is for people who connect apps or write code.

Apps that speak the OpenAI API (the OpenAI SDKs, Open WebUI, LibreChat,
opencode, aider, Codex CLI, n8n...) use AI Hub as their server: set the
base URL to `http://<host>:8080/v1` (apps given the URL without `/v1` work
too) and the model to an instance's name. `GET /v1/models` lists the running
instances (and the sleeping ones that [load on request](loading.md#load-on-request)).

| Endpoint | Served by | Notes |
|---|---|---|
| `GET /health`, `GET /v1/health` | AI Hub | Like llama-server's: `{"status":"ok"}`, public (no key). `?model=<name>` checks one model: 200 running, 503 loading or crashed, 404 stopped or unknown; with [load on request](loading.md#load-on-request) on, 200 with `"loaded"` for one a request would load. |
| `GET /v1/models`, `GET /v1/models/{id}` | AI Hub | Running instances, and with [load on request](loading.md#load-on-request) on also those a request loads (with `"state"`); `created` is when the instance started. |
| `POST /v1/chat/completions` | llama-server | Streaming, tools, `response_format`, `n`, `logprobs`, images (with an mmproj; inline as `data:` URLs, see below). AI Hub adds what llama-server lacks: `tool_choice` naming a function (or `allowed_tools`) always gets that call, the model writing its arguments under the function's schema; old `functions`/`function_call`; PDF and other `file` parts (read by Tika, plain text without it); spoken replies (`modalities: ["audio"]`, through a voice model); `store: true`. |
| `GET /v1/chat/completions`, `/v1/chat/completions/{id}` (+ `/messages`) | AI Hub | Completions sent with `store: true`: list (by `model`, `metadata[k]=v`), retrieve, update metadata, delete. Kept 30 days. |
| `POST /v1/completions` | llama-server | Legacy completions, with `echo`; a `suffix` runs llama-server's fill-in-the-middle (`/infill`, for code models). |
| `POST /v1/responses` (also over a WebSocket) | llama-server + AI Hub | The Responses API (Codex CLI, the Agents SDK). llama-server is stateless; AI Hub keeps each response (`store`, 30 days) and adds `previous_response_id`, `conversation`, `item_reference`, `background` (+ `/cancel`), structured output (`text.format`), forced functions, `input_file`. |
| `GET`/`DELETE /v1/responses/{id}`, `/{id}/input_items`, `POST /v1/responses/input_tokens`, `/v1/responses/compact` | AI Hub | Compact asks the model to summarize; the summary goes in a `compaction` item that later requests send back. |
| `/v1/conversations` (+ `/{id}`, `/{id}/items`, `/{id}/items/{item}`) | AI Hub | The Conversations API; a response with `conversation` reads and extends it. Kept until deleted. |
| `POST /v1/embeddings` | llama-server | Needs an embedding model started with `--embeddings` in its `extra_args`. `dimensions` shortens and re-normalizes the vectors. |
| `POST /v1/rerank` | llama-server | Not OpenAI's, but Open WebUI and others use it; needs `--reranking`. |
| `POST /v1/messages`, `/v1/messages/count_tokens` | llama-server | Anthropic's Messages API, for apps written against it. |
| `POST /v1/images/generations` | sd-server | `dall-e-*` and `gpt-image-*` names get the first image model. Without `response_format` each picture comes as both `b64_json` and `url` (kept for an hour, no key needed: the link can't be guessed). `stream: true` sends `image_generation.completed` events. No SVG or animation. |
| `POST /v1/images/edits`, `/v1/images/variations` | sd-server | Multipart like OpenAI's: `image[]` (or `image`), `mask`, `prompt`. Needs a model that edits (FLUX.2 klein, Qwen-Image-Edit...); a variation is an edit asking for one. |
| `POST /v1/audio/speech` | voice models | `response_format` `mp3` (the default, as at OpenAI), `opus`, `aac`, `flac` need ffmpeg; `wav` and `pcm` don't. `speed` needs ffmpeg; `stream_format: "sse"`. |
| `POST /v1/audio/transcriptions`, `/v1/audio/translations` | a model that hears | See below. |
| `GET /v1/realtime` (WebSocket), `POST /v1/realtime/client_secrets` | llama-server | llama-server's own Realtime API, relayed. A client secret (`ek_...`, 10 minutes or `expires_after`) lets a browser connect without the real key; the older `/v1/realtime/sessions` works too. |

Errors come as OpenAI's `{"error": {"message", "type", "param", "code"}}`, and
every answer carries an `X-Request-Id`. A non-streamed reply must start within
10 minutes (llama-server sends nothing until it is done); for longer ones use
`"stream": true` or set `--timeout <seconds>` in the instance's `extra_args`,
which AI Hub follows too. Pictures get their model's own `timeout`.
Images go inline: an `image_url` (or `input_image`, or an Anthropic image
`source`) must be a base64 `data:` URL. A link gets 400, because the model
server would fetch it from this machine, a way into your network for whoever
can call `/v1`. `file_url` is refused the same way (send `file_data`). The
Realtime API is relayed as it is; there llama-server itself refuses images on
private addresses.
OpenAI's cloud services (files, batches, vector stores, fine-tuning,
assistants, moderation, hosted agents, webhooks, the Live API, realtime phone
calls...) answer 404 with code `unsupported_endpoint`, as do hosted tools
(web search, file search, code interpreter): their calls are left out of a
model's input. Stored responses, conversations and completions live in
`chats.db`, so they need the chat history database. Each belongs to the API
key that made it: another key can't read, list, change, delete, continue or
refer to it, and gets the same 404 as for an id that doesn't exist. Without
keys, everyone shares them. What was stored before keys were added (or by an
AI Hub older than this) belongs to no key, so it shows only while there are
none.

Settings → OpenAI API:

- **API keys**: empty (the default) accepts any key or none from your network
  (never from the internet). With keys set, apps must send one as
  `Authorization: Bearer <key>` (`x-api-key` and `api-key` work too; a browser
  WebSocket sends it as the subprotocol `openai-insecure-api-key.<key>`); a
  missing or wrong key gets 401 `invalid_api_key`. Give each person their own
  key with a name, and optionally limits: requests per minute (`rpm`) and
  requests at the same time (`concurrent`), 0 meaning no limit. Over a limit
  the answer is 429 `rate_limit_exceeded` with `Retry-After`. A key can also
  be held to some models, expire, and have a daily token cap (below). Settings
  shows each key's requests and tokens today and over 30 days (kept 90 days in
  `chats.db`; tokens are what the model server reports). Only `/v1` takes
  keys; the dashboard has its own accounts (see [Users](users.md#users)). The
  global `host` is `127.0.0.1` by default, so the llama-servers themselves
  can't be reached around the key; another address asks for the admin's
  password.
- **Fallback model**: answers requests for model names that aren't running
  here, for apps with a fixed model (`gpt-4o`...). Off by default: those get
  404 `model_not_found`.

`cors_origins` in `config.yaml` lists the web pages that may call `/v1` from a
browser, such as a web chat app on another port (`["http://app.lan:3000"]`,
or `["*"]` for any page). Apps that aren't web pages don't need it. It is set
in Settings, Network and internet; changing it asks for the admin's password
again. Apps in Docker can reach the
host as `host.docker.internal`; other DNS names go in `allowed_hosts` (or send
a valid API key, which stands in for that check).

**A key shows whole only once.** Generate it (or type your own), copy it
for the app, and save: adding a key, or a new value for one, asks for the
admin's password. After that Settings shows only its start and end
(`sk-…abcd`) and never sends it whole again; to give someone a key again,
make a new one. Editing a key's name, limits, models or expiry, or removing
it, needs no password. Through the API, `GET /api/settings` returns each key
shortened with a `key_id`; send a key back with its `key_id` and an empty or
shortened `key` to keep its value.

**The config export hides the keys too**: Settings → Config file → Export
writes each key shortened, in its own quoting, and changes nothing else in
the file. Importing that file keeps the keys this AI Hub has: it finds each
shortened (or empty) key by its name and shortened form and writes it back
whole. A shortened key this AI Hub doesn't have (an export from another
machine) is refused: put the whole key in the file, or add it again in
Settings. A file that adds a key asks for the admin's password.

In `config.yaml` a key is a plain string (the older form: no name, no limits)
or a mapping:

```yaml
api_keys:
  - sk-lm-old-key
  - name: alice
    key: sk-lm-0f3c...
    rpm: 60          # requests per minute, 0 = no limit
    concurrent: 2    # requests at the same time, 0 = no limit
    models: [glm-4.5-air, "qwen*", flux3-klein]   # empty = every model
    expires: 2027-01-31        # works until midnight (server time); or an RFC 3339 time
    daily_tokens: 2000000      # input + output tokens per day (server time), 0 = no limit
```

What a key may use, all optional and editable in Settings → OpenAI API:

- **`models`**: instance names (chat, embedding, image, voice and hearing
  models alike), or patterns with `*` and `?` such as `qwen*`, matched
  ignoring case. A name no instance has yet is allowed (the model can be
  added later; Settings marks it). `/v1/models` lists only the models the key
  may use. OpenAI's own names go to the first model the key may use of the
  right kind: `dall-e-*`/`gpt-image-*` to an image model, `tts-1` to a voice,
  `whisper-1` to a model that hears; the fallback model counts only if the
  key may use it; a spoken chat reply uses the first voice it may use. Any
  other model gets 404 `model_not_found` with OpenAI's wording ("The model
  `x` does not exist or you do not have access to it."), which doesn't say
  whether the model exists. A realtime client secret (`ek_...`) carries its
  key's rules. `/v1/health?model=` stays public and unfiltered.
- **`expires`**: a date (the key works through that day, server time) or an
  RFC 3339 time. After it the key gets 401 `invalid_api_key` ("This API key
  expired on 2027-01-31."); from the internet that counts toward the
  wrong-key limit like a bad key. Funnel keeps running while any key is set,
  expired or not.
- **`daily_tokens`**: input + output tokens per day, counted like the usage
  in Settings, until midnight server time. Once a key has used them, requests
  that make a model work (chat, completions, responses, embeddings, rerank,
  messages, images, speech, transcription, realtime) get 429
  `insufficient_quota` with `Retry-After` set to the seconds until midnight;
  listing models and reading stored responses still work. The check is made
  before each request against what is already counted, so requests that are
  running when the cap is reached finish, and a day can end a little over
  the cap (by at most what those requests use).

## Crawl API

With Settings → Web tools → **Crawl API for apps** on (it needs the browser:
see [the crawler](web-tools.md#the-crawler)), AI Hub reads pages for your
apps at `/v1/crawl/`, with the same API keys, limits and CORS as the rest
of `/v1`:

```bash
curl -s http://ai-hub.lan:8080/v1/crawl/scrape \
  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{"url": "https://example.com/", "format": "markdown"}'
```

- **`POST /v1/crawl/scrape`**: `url`, `format` (`json`, the default:
  the page's main text; `markdown`; `raw`: the HTML), `wait` (`stable`,
  `load`, `networkidle`, `selector:<css>`), `timeout` (seconds, up to the
  setting's 120), `selectors` (name → CSS selector), `headers`, `scroll`,
  `remove_overlays`, `text_mode`, `content_filter` (`pruning`, or
  `bm25:<words>` to keep the parts about them). The answer has `url`,
  `status_code`, `title`, `content`, `metadata` and `extracted`.
- **`POST /v1/crawl/screenshot`** answers a PNG (`full_page` for the whole
  page).
- **Sessions** (`session_id`, `DELETE /v1/crawl/session/{id}`) and the
  caller's JavaScript (`js_code`, `js_only`, `js:` waits) answer 400 unless
  **Let apps keep a page open between calls** and **Let apps run their own
  JavaScript in pages** are on (each asks for the password).
- **Statuses:** 400 (also a local or private address), 415
  `{"error":"document"}` for a PDF or Office file, 429 too many sessions,
  502 the site failed, 503 `{"error":"challenge_detected","kind":…}` for a
  bot check, 503 `{"error":"crawler_unavailable"}` when the browser can't run
  (no Chrome), 504 timed out. Headers: `X-Crawl-Source: site-api`,
  `X-Crawl-Partial`, `X-Crawl-Truncated`, `X-Crawl-Cache`.
- **`GET /v1/crawl/health`** says `ok`, or `degraded` (503) when a browser
  is being replaced or Chrome can't start. **`GET /v1/crawl/openapi.yaml`**
  describes it all.

The crawl API answers only with an API key: while AI Hub has none, it
refuses every request, even from your network. Sessions and cached pages
belong to the key that made them. Requests reach only what page reading may:
never this machine, and private addresses only when `allow_hosts` names
them.

## On the internet (Tailscale Funnel)

AI Hub can put `/v1`, and nothing else, on the internet with
[Tailscale Funnel](https://tailscale.com/kb/1223/tailscale-funnel): people
anywhere use `https://<machine>.<tailnet>.ts.net/v1` with a key you gave them.
It needs a free Tailscale account, no domain and no open port on your router;
TLS ends on this server, so Tailscale can't read the traffic.

1. Install Tailscale on the server and sign in: `tailscale up`.
2. On Linux, let the service's user change Tailscale's settings (once):
   `sudo tailscale set --operator=<user>`. Without it Settings shows
   "Access denied".
3. Add a key in Settings → OpenAI API (Funnel waits until there is one).
4. Turn on Settings, Network and internet, Open the API to the internet (it asks for your password), and restart AI Hub when the bar asks. In `config.yaml` it is:

   ```yaml
   public_api:
     tailscale_funnel: true
     # https_port: 443        # 443, 8443 or 10000
     # max_concurrent: 8      # requests from the internet running at once
     # tailscale_bin: /usr/bin/tailscale   # default: PATH, then the macOS app
   ```
5. The first time, Tailscale asks to turn on Funnel and HTTPS certificates
   for the tailnet: Settings → Network and internet shows the link. It then shows
   the public address.

AI Hub runs `tailscale funnel --https=443 --set-path /v1
http://127.0.0.1:<manager_port>/v1` as a child process, so `/v1` is on the
internet exactly while AI Hub runs (or until every key is removed);
nothing is left in Tailscale's settings after it stops. Requests from the
internet always need a key (even when this network needs none), never reach
the dashboard or `/api`, count against `max_concurrent`, and are written to
the log with the caller's address (`[public] ...`). An address that sends 10
wrong keys in a minute gets 429 for the rest of that minute. Turning it on
or changing it in Settings asks for the admin's password again.

Good to know: Funnel is a Tailscale beta with bandwidth limits Tailscale
doesn't publish; the machine's name appears in the public certificate log;
non-streamed replies have no time limit on Tailscale's side (a 150-second one
was tested). For about a minute after Funnel starts (so after each restart of
AI Hub) one of Tailscale's two public addresses for the name may still
refuse connections, so some clients fail their first try.

**Speech to text.** `/v1/audio/transcriptions` and `/v1/audio/translations`
send the audio to a llama-server model that hears it: a model with an audio
projector (`mmproj`), such as Voxtral Mini 3B
(`ggml-org/Voxtral-Mini-3B-2507-GGUF`) or Qwen2.5-Omni 3B/7B, run as an
ordinary instance. `model` picks it by name; `whisper-1` and other names get
the fallback model if it hears, else the first running model that does
(llama-server's `/props` says which). Without `prompt` or `keywords` the
manager uses llama-server's own transcription route, with the model's own
speech-recognition prompt; with them (or for translation and streaming) it
asks the model in a chat. `response_format` can be `json`, `text`,
`srt`, `vtt` or `verbose_json`; the model gives no timestamps, so subtitles
spread the length of the audio over the sentences. `stream: true` sends
`transcript.text.delta` events. llama-server reads WAV and MP3; FLAC, OGG,
WebM and M4A need ffmpeg on the server, which converts them. Files are limited
to 25 MB, as at OpenAI.

**ffmpeg** (optional, `apt install ffmpeg`) is found on `PATH`. Without it
speech answers WAV for every format (MP3, the default, included) and ignores
`speed`.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
