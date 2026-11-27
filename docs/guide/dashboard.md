# Dashboard and GPU stats

See at a glance what your AI server is doing: how many questions it
answered, how fast, and how hard the graphics card is working.

## Dashboard

The Dashboard (the first page; the app reopens the page you used last) shows
what the models are doing, for the last hour, 24 hours, 7 or 30 days, or all
time:

- **Cards**: requests, errors (and the error rate), tokens in (and how much
  came from the prompt cache), tokens out (and the average generation speed),
  requests in flight (and queued in llama-server), uptime.
- **Charts**: requests by source (the chat page, the API from your network,
  the API from the internet) with errors; prompt and generated tokens per
  second; time to first token (median and 95th percentile). Point at a chart,
  or focus it and use the arrow keys, for every value at that time; "Show as
  table" lists them.
- **Models**: per instance its state, GPU, requests, errors, tokens, average
  speed, time to first token, what it is doing now (tok/s, KV cache, busy and
  queued requests), uptime and restarts.
- **GPUs**: load, VRAM, temperature or power per card over the last hour or
  day.
- **API and internet**: Tailscale Funnel's state, requests from the internet and
  your network, rejected ones, blocked addresses and the busiest keys.
- **Endpoints** (chat completions, responses, embeddings, images, speech...)
  with errors and request times; an **activity feed** (failed requests,
  crashes, restarts, Funnel and download changes, config edits, starts and
  stops); **storage** (disks, model files, the chat database).

What counts is every request that reached, or was meant for, a model: chat
replies, pictures, read-aloud, image descriptions and enhanced prompts on the chat page, and
`/v1` requests that generate something (listing models or fetching stored
responses don't count). A 5xx or a failed generation is an **error**; a 4xx
(a wrong key, a rate limit, a stopped model) is **rejected**. Tokens are what
llama-server reports; time to first token is only measured on streamed
replies. Counts are kept per minute for two days, per hour for 90 days and in
total for good, in `chats.db`, so they survive restarts (without the chat
database they last until AI Hub stops). GPUs and live instance values are
read every 15 seconds, whether or not the page is open, and kept in memory for
24 hours; the activity feed keeps 30 days.

## GPU stats

GPU load, temperature, power and VRAM show on the Dashboard, on the Instances
page and in a strip above every chat. They come from `rocm-smi` (AMD) or `nvidia-smi` (NVIDIA). With
`gpu_backend: vulkan` AI Hub uses whichever of the two is installed and
numbers cards by PCI bus, the order Vulkan uses. On macOS (`metal`) it reads GPU
load from `ioreg`; macOS doesn't expose GPU temperature without root.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
