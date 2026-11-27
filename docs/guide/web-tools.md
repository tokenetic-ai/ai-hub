# Web search and reading pages

The AI can search the internet and open web pages while it answers, then
tell you where it found things. Reading the pages you give it is on from the
start; web search needs SearXNG, a free search program that AI Hub can start
for you with Docker. For the technically minded: these are the chat tools
`web_search` and `fetch_url`, in the `web_tools` section.

## Web search in the chat

With `web_tools.search` on, the composer has a **Web** switch next to Think
(saved per chat, like Think). With it on, the model can call the tool
`web_search` while it answers: AI Hub runs the search, gives the model
numbered results, and the model answers citing them as [1], [2].

- **In the reply** each search is one collapsed line above the answer,
  "Searched the web: *lithium recycling* · 6 results · 0.8 s". Opening it shows
  the arguments and the results (title as a link, the site, the snippet, a
  date when the engine gives one). Under the answer, chips link the results it
  cites. Numbers go on across the searches of one reply, so [n] means one page.
- **SearXNG does the searching.** AI Hub asks a
  [SearXNG](https://docs.searxng.org/) server, which runs on this machine and
  asks Google, Bing, DuckDuckGo, Brave, Wikipedia and others, merges their
  results and ranks them. AI Hub reads its JSON answer: the results, and an
  answer or an infobox when SearXNG has one. SearXNG is a separate program:
  **Settings → Web tools → Web search → Start with Docker** downloads and
  starts it (see [Tika and SearXNG](#tika-and-searxng-in-docker) below), or
  give the address of a SearXNG you run yourself. Its `settings.yml` must list
  `json` in `search.formats`, and its bot limiter must be off for AI Hub
  (the one AI Hub starts has both).
- **When it fails** the search says why: SearXNG not running, the JSON
  format or the limiter in its way, or the engines it couldn't reach (a
  CAPTCHA, a timeout). Settings → Web tools shows its address, how many
  searches it answered and its last error. Engines and their keys (Brave's
  paid API, for example) are set in SearXNG's `settings.yml`.
- **Privacy.** Only the search words leave this machine, from SearXNG to the
  engines; nothing else from the chat. Results are kept 10 minutes in
  memory, so asking again doesn't search again. AI Hub reaches SearXNG
  without `HTTP(S)_PROXY` and without following redirects. A SearXNG on
  another machine asks for the admin's password when it's set, since the
  searches then go there.
- **Who.** `users: false` keeps it from accounts with the user role.
  `approve: ask` makes every search wait for the person chatting: a card in
  the reply shows the query, with Allow once, Allow in this chat, or Deny
  (with a reason the model is told). The general default, whether the switch
  starts on, is **Web search in new chats** in Settings → Chat (off); a chat
  where someone flipped the switch keeps its choice.
- **Models.** The switch shows only for models that can call tools: llama-server
  with `--jinja` (on by default here) and a chat template with tool calls
  (Qwen3/3.5, Llama 3.x, Mistral, gpt-oss...). Quantized KV caches (`q8_0`,
  AI Hub's default, and `q4_0`) make tool calls less reliable; if a
  model writes broken calls, try `cache_type_k: f16` for that instance (more
  VRAM). A reply makes at most `max_rounds` rounds of tool calls (10), then
  answers with what it has.

In Settings → Web tools, or in `config.yaml`:

```yaml
web_tools:
  max_rounds: 10
  search:
    enabled: true
    url: http://127.0.0.1:8888   # your SearXNG
    safe_search: moderate        # off | moderate | strict
    approve: auto                # or ask
    users: true
```

## Tika and SearXNG in Docker

[Apache Tika](chat.md#setting-up-tika) (reading documents) and SearXNG (web
search) are separate programs that AI Hub uses but doesn't contain. Both run
well in [Docker](https://docs.docker.com/get-started/get-docker/) (Docker
Desktop on a Mac, Docker Engine on Linux).

**From Settings.** The Apache Tika card (Add-ons) and the Web search card
(Web tools) each have **Start with Docker**. AI Hub writes its Docker files
next to its config (`services/`), runs `docker compose up -d`, waits until
the service answers, turns the feature on at its address on this machine and
asks for a restart. The first start downloads the image (SearXNG about
200 MB, Tika with OCR about 1.4 GB). **Stop** stops the container; it starts
again with Docker unless stopped. SearXNG's secret is made once and kept in
Settings → System → Secrets (`SEARXNG_SECRET`). On Linux, AI Hub's user must
be allowed to use Docker (`sudo usermod -aG docker <user>`, then restart AI
Hub).

**By hand,** from the AI Hub folder:

```bash
docker compose -f deploy/docker-compose.yml up -d tika
SEARXNG_SECRET=$(openssl rand -hex 32) docker compose -f deploy/docker-compose.yml up -d searxng
```

Then set the addresses in Settings: Tika at `http://127.0.0.1:9998`,
SearXNG at `http://127.0.0.1:8888`. Both listen only on this machine. Tika
runs read-only with 2 GB of memory; SearXNG's `deploy/searxng/settings.yml`
turns on its JSON API and turns off its limiter.

**Versions.** `deploy/docker-compose.yml` pins each image to an exact
version (Tika `4.2.0-2-full`, SearXNG `2026.11.23-a7163d091`), so a new
release upstream never changes what runs. A newer AI Hub may move them on;
pressing **Start with Docker** again (or running the command above) then
fetches the new one. To move one yourself, put a newer tag from Docker Hub in
that file (check it exists with `docker manifest inspect <image>:<tag>`) and
start it again.

## Reading web pages in the chat

Reading pages is **on by default**: the composer has a **Read pages** switch
(saved per chat), and it starts on in new chats. With it on, the model can
call `fetch_url` to open an http(s) page and read its main text as Markdown:
a search result, or a link you gave ("go to example.com and tell me what it
says"). Settings → Web tools → **Read pages** turns the tool off for
everyone; Settings → Chat → **Read pages in new chats** makes the switch
start off (`chat.read_pages: false`), and a chat where someone flipped it
keeps its choice. It works with models that can call tools, like web search
above.

- **What it reads.** HTML pages lose their menus, ads and footers (the
  extraction is go-trafilatura's, with a fallback to the whole
  cleaned page on hub and list pages); headings, links, lists, tables and code
  stay. Plain text, Markdown, CSV, JSON and XML come as they are. PDFs and
  Office files go to Tika when the `tika` section is set (only the file's
  extension goes with them), else the model is told there's no document
  reader. Pictures and other files are refused. Reddit threads are read from
  Reddit's JSON when Reddit answers. Pages that need JavaScript to show
  anything, and sites behind bot protection (Cloudflare, DataDome,
  PerimeterX, Akamai), give the model a clear error instead of a challenge
  page, unless the crawler's browser is on (see [The crawler](#the-crawler)). A long page comes in parts (12,000 characters by default, fewer on a
  small context): each part says where the next starts, and `focus` keeps only
  the parts about a few words.
- **In the reply** each page is one collapsed line, "Read: *example.com/page*
  · 48 KB · 0.4 s"; opening it shows the page's title, its final URL (after
  redirects), the site, its date and the start of the text.
- **Private addresses are refused.** The model picks the URLs, so
  AI Hub checks the address each connection actually goes to: names
  that resolve to a local or private address, DNS rebinding and redirects
  into the network are all refused, as are this machine's own addresses (the
  manager, the llama-servers, sd-server, the voice server) and literal forms
  like `127.1` or `0x7f.1`. Only http and https, no user names or passwords in
  URLs, at most 5 redirects, no `HTTP(S)_PROXY`. To let the model read an
  intranet site, name it in `allow_hosts` (host names, `*.corp.lan`,
  addresses or CIDRs); this machine stays refused even then.
- **Limits.** At most `max_bytes` (5 MB) of an answer is read and `timeout`
  (20 s) per fetch; one request a second per site, two at once. Pages are
  kept 30 minutes in memory, so reading on in a page doesn't fetch it again.
- **Prompt injection.** A page can contain text written to steer the model
  ("ignore your instructions and…"). The model is told that tool results are
  data, not instructions, but small models don't always listen: treat what a
  model says after reading pages with the care you'd give the pages, and use
  `approve: ask` where that matters.
- **Who.** `users: false` keeps it from accounts with the user role;
  `approve: ask` makes every page wait for the person chatting.

```yaml
web_tools:                # also in Settings → Web tools
  fetch:
    enabled: true
    approve: auto         # or ask
    users: true
    max_bytes: 5MB        # 64KB to 32MB
    timeout: 20s
    allow_hosts: []       # private hosts the model may open: wiki.lan, *.corp.lan, 10.1.0.0/16
```

`go test -tags live -run TestLiveFetch -v ./internal/webtools` opens a few real pages from this
machine and prints what the model would get.

## The crawler

A headless browser for pages that need one, answers from site APIs, and an
API for apps, all built into AI Hub: nothing extra to install but Chrome.
**Everything here is off until you turn it on** in
Settings → Web tools, and the switches marked below ask for your password.
A change takes effect after a restart, which Settings offers.

### Browser for pages that need one

With **Browser for pages that need one** on (password), `fetch_url` reads a
page with plain HTTP as before, and uses a headless Chrome on this machine
only when the page needs it: it shows no text without JavaScript, or a bot
check stopped the plain read. Checks that pass by themselves in a browser
(Cloudflare's "Just a moment", Akamai's) usually do; captchas (DataDome,
PerimeterX) still end with a clear error. **For every page** uses the
browser first, and plain HTTP only for documents. The reply's card and the
model both see when a page was read with the browser.

- **Chrome.** AI Hub uses Google Chrome or Chromium installed on this machine
  and finds it by itself (Settings shows which). It never downloads one by
  itself: on a machine without Chrome, the card offers **Download Chrome for
  Testing** (Google's official build for automated browsing, about 100 MB,
  into AI Hub's cache folder; it asks for your password, and a restart then
  uses it). It doesn't update by itself: the card then offers **Update Chrome
  for Testing**. Google makes none for ARM Linux.
  - Mac: install Google Chrome.
  - Linux: Google Chrome's `.deb` or `.rpm` from google.com/chrome, or your
    distribution's `chromium`. Ubuntu's `chromium` is a snap; it works (AI
    Hub keeps its profile in the snap's own folder), but Google Chrome is
    simpler. ARM Linux has no Google Chrome: use the distribution's
    Chromium.
  - Another path: **Chrome or Chromium** (password, as for any program).
- **Running.** AI Hub starts Chrome when a page first needs it, keeps
  **Browsers at once** (1) running, and stops them after **Stop it after
  this long unused** (5 minutes). Each takes a few hundred MB of memory and
  runs on the CPU, never on the GPUs. Chrome runs in its own sandbox; **Run
  Chrome without its sandbox** (Advanced, password) is only for machines
  where it can't start one.
- **Safe by design.** Every request the browser makes (the page, its
  redirects, images, scripts, frames, WebSockets) goes through a proxy
  inside AI Hub that applies the same address check as `fetch_url`: no
  private address unless `allow_hosts` names it, and never this machine.
  Each page opens in a fresh private window, closed after it (no cookies or
  storage carry over, apart from bot-check pass cookies, kept per site for up
  to 30 minutes); downloads are refused; pop-ups and dialogs are closed. A
  page past its time is closed. AI Hub drives Chrome through pipes, not a
  network port, so no other program on the machine can, and Chrome gets
  none of AI Hub's environment (its secrets).
- **What it says it is.** By default the browser says what it is: an
  automated headless Chrome (`HeadlessChrome` in its User-Agent,
  `navigator.webdriver` true), so many sites refuse it. **Look like a regular
  browser** (Advanced, password) makes it pass for an ordinary one: a
  regular PC's profile per page, scripts that hide automation, and with
  **Say pages were opened from Google** a Google referrer. Some sites' terms
  forbid it; it's your choice.
- **Page handling** (Advanced): scroll to load more (2 s at most), wait for
  the page to settle (4 s), remove cookie banners and pop-ups (removed, never
  clicked, so nothing is accepted on your behalf), don't load ads and
  trackers, text only (no pictures, fonts, media), canvas noise, the largest
  page HTML (5 MB), and pages whose certificate doesn't check out
  (password).

### Answers from site APIs

With **Answers from site APIs** on (password), links to sites that block
readers are answered from their public APIs instead: scholarly articles
(DOI links, ScienceDirect, ResearchGate) from Crossref, OpenAlex and
Semantic Scholar, and Stack Exchange questions (Stack Overflow, Super User,
Server Fault and the others) from its API. The page's address goes to those
services. A **contact email** makes Crossref and OpenAlex answer faster;
keys raise the free limits: add `OPENALEX_KEY`, `SEMANTIC_SCHOLAR_KEY` or
`STACKEXCHANGE_KEY` in Settings → System → Secrets. **YouTube videos**
(password) answers video links with the title, channel, description and
transcript from YouTube's own player API; it isn't an official API and
changes now and then, so any failure reads the page instead.

### Crawler network

- **Pacing:** **Requests a second to one site** (1), **Requests at once after
  a pause** (1) and **Requests open to one site** (2), for page reading and
  the browser alike. A site that answers 403 or 503 waits 2 s before its next
  request, 5 s after a 429, never more than a quarter of the time left.
- **Keep a read page for** 30 minutes, so reading on doesn't fetch it again.
- Advanced: Reddit through its JSON (on), the largest page the reader works
  through (2 MB) and the most text kept (2 MB), **DNS over HTTPS**
  (Cloudflare's, password: the names of the pages people read go to
  Cloudflare), and **a proxy** for the browser and the site APIs (password).
  AI Hub checks every address first and gives the proxy the checked address,
  never the name, through `CONNECT` tunnels, plain `http` included: the proxy
  must allow `CONNECT` to port 80 as well as 443 (Squid: add 80 to
  `SSL_ports`).

### Crawl API for apps

**Crawl API for apps** (password, needs the browser) serves an API that reads
pages for your apps at `/v1/crawl/`, with `/v1`'s API keys:
`POST /v1/crawl/scrape`, `POST /v1/crawl/screenshot`, `DELETE /v1/crawl/session/{id}`,
`GET /v1/crawl/health` and `GET /v1/crawl/openapi.yaml`. See
[the API guide](api.md#crawl-api).

```yaml
crawler:                  # also in Settings → Web tools; all off by default
  browser:
    enabled: true         # asks for the password
    mode: auto            # or always
    chrome_path: ""       # empty: found by itself
    pool_size: 1          # 1 to 4
    idle_stop: 5m
    timeout: 30s
    regular_browser: false
  sites:
    enabled: true
    youtube: false
    contact_email: ""
  api:
    enabled: false
  host_rps: 1
  cache_ttl: 30m
```

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
