# VRAM check, load on request and the capability check

AI models need a lot of memory on the graphics card (VRAM). This page
explains how AI Hub checks that a model fits before it starts one, how
several models can share a card by loading only when they're needed, and
how AI Hub tests what each model can really do.

## VRAM check

Before a model starts, AI Hub works out how much VRAM it needs on each of
its GPUs and whether that is free; while it runs, it reads how much it really
uses. The best source it has wins:

1. **Measured**: what this exact config (binary, model file, arguments, GPUs)
   really used after its last start, read from the kernel driver per process
   (`/sys/class/kfd/kfd/proc/<pid>/vram_*` on ROCm; DRM `fdinfo` on Vulkan;
   `nvidia-smi` on CUDA), summed over the instance's process group. Kept in
   `chats.db` (`model_runs`) with its load time.
2. **Estimated by llama-server**: llama.cpp b11930 or newer sizes the model,
   context and compute buffers per GPU without loading the weights (the
   router's measure role). It runs once per config, one at a time.
3. **Estimated by llama-fit-params**, when it sits next to `server_bin`
   (an approximation of the server).
4. **The preset's figure** for image and voice models (the tables below).
5. **A rough guess**: the GGUF's size plus 1.5 GB, marked as such.

A vision projector (`--mmproj`, or the `mmproj-*.gguf` beside an `-hf` model) is
added on the first GPU. An `-hf` model that isn't downloaded yet is unknown
until it is.

- **Instances page**: a running model shows what it uses ("20.9 GB in use"); a
  stopped one what it needs and whether it fits now ("needs ~18.3 GB, fits,
  21.0 GB free", or in red "8.4 GB short"); hover for the source. Each GPU card
  has a stacked bar: each model's share in its own colour, other processes in
  grey, free space, and the margin hatched at the end. The chat's GPU strip
  popover shows the same bars.
- **Start**: a start that won't fit asks first ("qwen-32b needs 18.9 GB on
  GPU 2; 16.6 GB are free. Start anyway?"). **Start all** starts what fits, one
  after another, and names the ones it skipped. Models with `auto_start` start
  anyway at boot; the log warns about those that may not fit.
- **Margin**: `vram_margin_mb` (Settings → Supervisor, default 1024, 0–8192) is
  kept free on every GPU by these checks.
- **Instance editor**: **Check VRAM** shows the draft's model, context and
  compute per GPU and what would be left free. Run it after changing the
  context, cache type or GPUs.
- **Out of memory**: a model whose log reports an allocation failure (or
  llama.cpp's "failed to fit params") and then exits while loading is marked
  "out of VRAM on GPU n: needs ~X GB, Y GB were free" and is **not restarted**:
  a retry can't fit until something else stops. The warning alone, when the
  model loads anyway, shows on its row.
- **Dashboard → Models** has a VRAM column.

A stopped model's VRAM can take a few seconds to show as free; for 10 seconds
after a stop the check counts it as free already.

## Load on request

More models than the GPUs hold at once can share them: a model set to **load
on request** sleeps until a chat message or an API request needs it, loads
(unloading idle on-request models on its GPUs first if it doesn't fit), answers,
and unloads again after it has been idle for a while.

Turn it on in Settings → Load on request, then pick per instance in its editor
under **Loading**:

- **Always on**: starts with AI Hub and stays loaded; never unloaded to
  make room. (`auto_start: true` in older configs.)
- **On request**: loads when needed, unloads when idle. With the switch in
  Settings off it is a manual model, and the Instances page says so.
- **Manual**: as before: runs while you started it, never unloaded by the
  manager. (`auto_start: false` in older configs.)

Voice, image-reader and prompt-enhancer models stay always on; image models
can load on request too ([below](#image-models-on-request)).

```yaml
on_demand:              # Settings → Load on request
  enabled: true         # the switch; off = models load only by hand
  idle_unload: 30m      # unload an on-request model idle this long; 0 = never
  load_timeout: 10m     # longest a request waits for its model (10s-1h)
  keep_min: 1m          # loaded at least this long before another may unload it
  max_waiting: 64       # requests waiting per model; more get 503 at once
  warm_evict_after: 5m  # a warm-up may only unload models idle this long
  batch_window: 20s     # a model about to be unloaded still serves what waited before
  preload_after: 5m     # a home model comes back after its GPUs are free this long
instances:
  - name: qwen3-32b
    load: on_demand     # always | on_demand | manual
    idle_unload: 2h     # optional, this model only (0 = never)
    preload: true       # a home model (below)
    load_mode: none     # optional: llama-server's -lm for this model
```

**How it decides.** When a sleeping model is asked for, AI Hub works out
what it needs (the [VRAM check](#vram-check)'s numbers). If that is free it
starts it. If not, it unloads on-request models on the same GPUs that have no
request running or waiting: of every set of them that frees enough room, the
one that is quickest to load again (their usual load times; 30 s when a model
hasn't loaded yet), the least recently used among equals; then it waits until
the driver shows their VRAM free (at most 15 seconds). Always-on
and manual models are never unloaded. If unloading every on-request model
still wouldn't make room, the request fails at once and says what holds the
GPU ("qwen3-32b needs 18.9 GB on GPU 2, which has 32.0 GB with 1.0 GB kept
free; always-on and manual models use 20.4 GB there (glm-4.5-air)"). If only
busy models stand in the way, it waits for them to finish; new requests for
them queue behind the load, so a busy model can't keep it waiting forever.
Requests that were already waiting for such a model when the load came (it
was still starting, say) are served first, for at most `batch_window`.
When several loads wait, the chat goes first, then API requests from the
network, then those from the internet, then warm-ups and home models, each in
arrival order; a chat load may also take over a model an API load was waiting
to unload.
A model stays loaded at least `keep_min` before another may unload it, so two
models asked for in turn don't keep swapping. One model loads at a time; many
requests for the same sleeping model share one load. A model that runs out of
VRAM while loading is tried once more after every idle on-request model on its
GPUs is unloaded; one that crashes while loading isn't restarted (the next
request tries again).

**Idle unload.** An on-request model with no request running or waiting is
unloaded after `idle_unload` (its own value, else the global one), however it
was started: by a request or by hand. The Instances page shows it: "Idle 12
min · unloads in 18 min".

**Waiting.** A request waits at most `load_timeout` for its model (the load
itself goes on). In the chat the reply's status line says what it waits for
("unloading glm-4.5-air to make room", "loading qwen3-32b (12 s of about 25
s)"); Stop ends the wait. Users (see [Users](users.md#users)) can't start or stop
models, but a sleeping model is in their picker ("loads when you send, about
25 s") and their message loads it.

**On `/v1`:**

- `GET /v1/models` lists on-request models too, with an extra `"state"`:
  `"loaded"`, `"loading"` or `"unloaded"`. `GET /v1/health?model=` answers
  200 `{"status":"ok","loaded":false}` for a sleeping one.
- A streamed request (`"stream": true` on chat completions, completions,
  responses, messages) that waits more than 2 seconds gets its 200 and
  event-stream headers at once and then a comment line every 5 seconds
  (`: loading qwen3-32b (12 s of about 25 s)`), which clients skip and which
  keeps proxies such as nginx (60 s by default) from closing it. If the load
  then fails, the error comes in the stream: `data: {"error": {...}}` and
  `data: [DONE]` (a Responses or Messages `error` event).
- Other requests wait without a byte, then get their answer, or 503
  `model_not_ready` (with `Retry-After` when the wait timed out or
  `max_waiting` requests already wait).
- Realtime loads its model before the WebSocket upgrade; a Responses
  WebSocket loads per `response.create`; a background response stays
  `queued` while its model loads.
- An API key that may not use a model can't wake it: the key is checked first.

The Dashboard counts the requests that waited and how long (apart from the
time to first token and duration), shows loads, idle unloads and unloads to
make room in the activity feed, and per model how many loads and how long
they take.

A **Start** of an on-request model that doesn't fit offers **Make room**: the
idle on-request models on its GPUs are unloaded and it loads
(`POST /api/instances/{name}/start?make_room=1`).

**Warm-up.** Picking a sleeping model in the chat, or opening a chat whose
model sleeps, starts loading it before you send ("warming up…" in the
picker), but only if it fits without unloading a model that is busy or was
used within `warm_evict_after`; otherwise nothing happens and your message
loads it as usual. The page asks at most every 10 seconds per model, the
server takes one warm-up per user (or address) every 10 seconds, and users
may warm on-request models too (`POST /api/instances/{name}/warm`).

**Home models.** An on-request model with **Home model** on (`preload: true`)
loads when AI Hub starts, and again whenever its GPUs have been free of
other on-request work for `preload_after` after another model pushed it out.
It never unloads for being idle (that's the point), but a request for another
model may still unload it, like any on-request model. An admin's Stop keeps it
down until it is used or started again.

**Load mode.** Settings → Server defaults → **Load mode** passes llama.cpp's
`-lm` (b10105 and later) to every llama-server, and an instance can override
it under Overrides: `default` passes nothing (llama-server's own mmap, as
before), or `mmap`, `none` (buffered reads into pinned memory) or `dio`
(direct I/O, around the page cache). Leave it on default unless another one
loads faster on your machine. An
`-lm` in extra_args wins; a build known to be older than b10105 gets no flag
and the row says why. llama.cpp b10875 (Sept 2026) removed `--no-mmap`,
`--mlock`, `--mmap` and `--direct-io` (`-dio`): Settings, the editor and
config import refuse them, and a config.yaml that still has them loads with a
warning in the log and on the instance's row (llama-server won't start with
them).

**Keep models in RAM** (Linux). Settings → Keep models in RAM reads the model
files (all parts and the projector) of the most recently used on-request
models into the page cache in the background, up to a budget, so loading one
again reads RAM instead of the disk. It reads at idle I/O priority, at most
1 GB/s, pauses while any model loads, and stops before `MemAvailable` would
drop below the reserve plus each loaded model's prompt cache (llama-server's
`--cache-ram`, 8 GB unless set). With **Pin them** the files are mlocked
inside AI Hub so the kernel can't drop them; that needs
`LimitMEMLOCK=infinity` in the service (`install.sh` sets it on Linux), and
without it the card says so and the files are only read. The card lists each
file and how much of it is in RAM; the Instances and Models pages show
"In RAM", and the Dashboard's storage card the page cache used by model
files. With `load_mode: dio` a model reads around the page cache, so the card
warns that the tier doesn't help it. Off by default.

```yaml
ram_cache:              # Settings → Keep models in RAM
  enabled: true
  budget_gb: 96         # model files kept, most recently used first
  reserve_gb: 16        # always left free (plus the prompt caches)
  lock: false           # true: mlock them (LimitMEMLOCK=infinity)
load_mode: none         # Settings → Server defaults; default = no -lm flag
```

<a id="image-models-on-request"></a>**Image models on request.** An image
model with `load: on_demand` in `image_generation` gets its
files at boot but loads only when a picture is asked for, in the chat or on
`/v1/images/*`, and unloads when idle. It only ever unloads other on-request
image models to make room: chat models are never unloaded for an image and
the reader, the voices and always-on image models never are. Everything stays
on its GPU. On a 32 GB GPU that also runs the image reader (`qwen3.5-4b`,
about 4.5 GB) and two voices (about 5 GB), which leave about 22 GB, this is
what fits at once, by the presets' figures:

| Preset | VRAM | Fits next to it on that GPU |
|---|---|---|
| `flux2-klein-4b` | 10 GB | one of `flux3-klein`, `z-image-turbo` (22 GB: tight, no room for sd-server's peaks); best alone |
| `flux3-klein`, `z-image-turbo` | 12 GB | `flux2-klein-4b` only (as above); not each other (24 GB) |
| `qwen-image-2.1-turbo` | 20 GB | nothing |
| `qwen-image-edit-2511` | 24 GB | nothing, and only without both voices loaded |

So on such a GPU the useful setup is one always-on image model or several on
request that take turns.

```yaml
image_generation:
  enabled: true
  server_bin: /home/you/stable-diffusion.cpp/build/bin/sd-server
  models:
    - {model: flux2-klein-4b, gpu_ids: [0], load: on_demand}
    - {model: z-image-turbo, gpu_ids: [0], load: on_demand}
```

## What a model can do (the capability check)

A model's chat template says what it supports, but not whether it really
works. So the first time a chat model is ready with new settings, AI Hub
asks it a few short questions, taking well under a minute:

- **Answers:** a plain question, timed: the **tokens/s** label.
- **Uses tools:** it is offered a pretend weather tool and must call it
  with sensible arguments, both in one answer and while streaming. Web
  search, Docs and MCP tools all depend on this.
- **Sees pictures** (only for models with a picture projector): what colour
  a red square is.
- **Thinking off** (only for models that think): with the chat's Thinking
  switch off, it must answer without thinking.

The Instances page shows the results under each model ("✓ Uses tools",
"✗ Can't use tools", "38 tokens/s"), with a warning when tools failed; the
chat's model list shows them too, and the message box shows **Tools may
fail** when the model's template claims tools but the test failed. **Test
again** asks again, for example after updating llama.cpp.

The check runs only while the model has nothing else to do: it never loads
a sleeping model, never keeps one loaded, and stops at once when someone
starts chatting, trying again a little later. Its questions aren't counted
on the dashboard. Results are kept per model setup (model file, arguments,
GPUs), so changing a model's settings checks it again; image, voice and Docs
models aren't checked.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
