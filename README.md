# AI HUB

![AI HUB: your own AI server at home, by Tokenetic AI. Chat, Docs, Web, Images, Voice, Dashboard and Cloud for the whole family](docs/images/ai-hub-home.png)

**By [Tokenetic AI](https://tokenetic.ai)** · [Website](https://tokenetic.ai) ·
[Tokenetic AI Cloud](https://app.tokenetic.ai/) ·
[AI Hub Enterprise](#ai-hub-enterprise) ·
[Hugging Face](https://huggingface.co/Tokenetic-AI) ·
[X](https://x.com/tokenetic_ai)

**Your own AI server at home.** AI Hub turns a computer you already have, a
Mac or a Linux PC with a graphics card, into a private AI for your whole
family: one chat that everyone opens on their phone or laptop. It can read
your documents, search the web, make pictures and read its answers aloud.

The AI models run on your own machine, so your conversations stay at home,
with no subscription and no fee per message. You set it up once; your family
just signs in and chats.

- **Private.** Chats and documents stay on your computer. Cloud models are
  there only if you want them. Once a day AI Hub asks GitHub whether a new
  version is out, sending nothing but its version number; one switch in
  Settings → About turns that off.
- **Easy for everyone.** Family members get a simple chat, join by scanning
  a QR code, and can add it to their phone's home screen like an app.
- **Free at home.** No cost for personal and other noncommercial use. For a
  business there's [AI Hub Enterprise](#ai-hub-enterprise).
- **Room to grow.** Bigger models when you have the hardware, large cloud
  models from the [Tokenetic AI Cloud](https://app.tokenetic.ai/) when you
  need them, and an OpenAI-compatible API for your other apps.

Under the hood, AI Hub runs open models with
[llama.cpp](https://github.com/ggml-org/llama.cpp): it starts them, keeps
them healthy, and loads and unloads them as they're needed, all from one
program on one port.

## What you get

| Feature | What it does | Guide |
|---|---|---|
| **Chat** | A chat like the big AI apps: saved conversations and folders, files and pictures, math and diagrams; a reply keeps going if you close the tab | [chat](docs/guide/chat.md) |
| **Family accounts** | You run it, your family just chats: private chats for everyone, a simple view, friendly model names, an invite QR code | [users](docs/guide/users.md) |
| **Your documents** | Put documents in a project and ask about them: answers point to the passage they come from | [docs](docs/guide/docs.md) |
| **Web search and pages** | The AI searches the web and reads pages while it answers, and says where it found things; reading pages is on from the start, search needs SearXNG | [web tools](docs/guide/web-tools.md) |
| **Pictures** | Make pictures from a description, or change one you attach | [images](docs/guide/images.md) |
| **Read aloud** | Replies read aloud, in several voices and languages | [speech](docs/guide/speech.md) |
| **Speak instead of typing** | A microphone in the chat: your words are turned into text on this machine; with read aloud, talk without the keyboard | [chat](docs/guide/chat.md#speak-instead-of-typing) |
| **Cloud models** | Large models from the Tokenetic AI Cloud next to your own: sign up at [app.tokenetic.ai](https://app.tokenetic.ai/), paste one key, and choose who may use them and how much | [cloud](docs/guide/cloud.md) |
| **Dashboard** | How busy your AI is: questions, speed, and the graphics card's load, temperature and memory over time | [dashboard](docs/guide/dashboard.md) |
| **Model library** | Every chat model Unsloth publishes, fitted to your machine: three recommended for it, the popular ones, each size and quality marked as fitting or not, and one click to download and set up | [quick start](#quick-start) |
| **Model loading** | Checks that a model fits before it starts; loads models when they're asked for and unloads idle ones; tests what each new model can really do (tools, pictures, speed) | [loading](docs/guide/loading.md) |
| **For your apps** | An OpenAI-compatible API (`/v1`) for the OpenAI SDKs, Open WebUI, n8n, aider, Codex CLI…; API keys with limits | [api](docs/guide/api.md) |
| **Tools (MCP)** | Tools from MCP servers in the chat, each call approved first | [mcp](docs/guide/mcp.md) |
| **Connected apps** | Apps such as the AI HUB browser extension chat as you, connected with a code you approve; no password typed into them | [apps](docs/guide/apps.md) |
| **Crawler** | A built-in browser for pages that need one, answers from site APIs, and a crawl API for apps at `/v1/crawl/`; off until you turn it on | [web tools](docs/guide/web-tools.md#the-crawler) |
| **From outside the home** | The API (and only the API) on the internet through Tailscale Funnel | [api](docs/guide/api.md#on-the-internet-tailscale-funnel) |

The chat, accounts, the dashboard and the API work right away. Reading web
pages is on from the start; everything else is off until you turn it on in
Settings.

## Quick start

**What you need**: a Mac with Apple silicon and 16 GB of memory or more, or a
Linux PC with a GPU (8 GB of GPU memory or more). It also runs on a CPU, but
slowly. Windows isn't supported.

**1. Get the AI engine (llama.cpp's `llama-server`) and Go 1.26.11+.**

- **Mac**: `brew install go llama.cpp`. (An older Go, from 1.21 on, fetches
  1.26.11 by itself on the first build.)
- **Linux**: take a release build for your GPU from
  [llama.cpp's releases](https://github.com/ggml-org/llama.cpp/releases) and
  unpack it so it's at `~/llama.cpp/build/bin/llama-server`, or build it
  there ([how](docs/INSTALL.md#3-llama-server)). AI Hub also finds it on
  `PATH`, in `/usr/bin` or `/usr/local/bin`, `~/workspace/llama.cpp/build/bin`
  and `/opt/llama.cpp/build/bin`. If it isn't found, the installer says how to
  get it.

**2. Install AI Hub:**

```bash
git clone https://github.com/tokenetic-ai/ai-hub && cd ai-hub
bash install.sh
```

`install.sh` sees which system it is on:

| | macOS | Linux |
|---|---|---|
| Runs as | a login item in your account (no `sudo`) | a systemd service under your account (asks for `sudo`) |
| Starts | when you log in | at boot |
| Program and data | `~/Library/Application Support/AI Hub` | `/usr/local/bin/ai-hub`, `/etc/ai-hub` |
| Log | `~/Library/Logs/AI Hub/ai-hub.log` | `journalctl -u ai-hub -f` |

**3. Open AI Hub** (on a Mac it opens by itself; on Linux the installer prints
the address, `http://<this machine>:8080/`) and create your admin account. A
few setup steps follow, made for a phone too: AI Hub shows the three models
that fit this machine best and sets up the one you pick (step 4 below, in one
tap), you add your family's
accounts and see the code they scan, and you turn on extras (web search, read
aloud, documents, a nightly backup). Each step can be skipped; Settings →
About runs them again.

**4. Your first model.** The **Models** page opens on the **Model
library**: every chat model [Unsloth](https://huggingface.co/unsloth)
publishes on Hugging Face, fitted to this machine. At the top, **Recommended
for this machine** shows three, best first. Press **Download and set up**:
AI Hub downloads the model (and its vision file, for models that see
images), checks every file against its published SHA-256, and sets it up as
*Assistant*, **Always on**, ready to chat. What it picks first:

| Your machine | It picks | Download |
|---|---|---|
| Graphics card with 4 GB | Qwen3.5 2B | 1.9 GB |
| Graphics card with 6–8 GB | Qwen3.5 4B | 3.3 GB |
| Graphics card with 10–16 GB | Qwen3.5 9B | 6.4 GB |
| Graphics card with 24 GB or more | Qwen3.8 27B | 17.3 GB |
| Mac with 8 GB | Gemma 4 QAT E2B | 3.4 GB |
| Mac with 16–32 GB | Qwen3.5 9B | 6.4 GB |
| Mac with 48–128 GB | Gemma 4 26B-A4B | 17.0 GB |
| Mac with 192 GB or more | Qwen3.5 122B-A10B | 72.6 GB |
| No graphics card, 8 GB of RAM | Qwen3.5 0.8B | 0.7 GB |
| No graphics card, 16 GB of RAM | Gemma 4 E2B | 3.9 GB |
| No graphics card, 24 GB of RAM or more | Qwen3.5 4B | 3.3 GB |

It recommends popular, recent, general chat models from well-known labs
whose 4-bit file fits with room for a long chat (32K tokens or more) and
answers at a good pace on this machine; the second and third come from other
makers. Below them, **Popular right now** shows the most downloaded models
of the month, and **All models** every one, a card per family: pick a size
(a green dot fits, amber only just fits or runs slowly, an empty one is too
big) and a quality (2-bit to 8-bit; 4-bit is the usual choice), then
**Download and set up**. Search and the filters (**Fits this machine**,
**Sees images**, **Thinks first**, **Code**) narrow the list. Each model has
its own licence, separate from AI Hub's; a card says when a licence may
limit business use, so read the model's card on Hugging Face (the link on
each card) before using one in a business. For a model from another
publisher, **Other repos** downloads any GGUF repo: type it, press **Find
quants**, pick one and **Download**, then add it on **Instances**, where
**Check VRAM** tells you before you start it whether it fits. **On disk**
lists what you have.

**5. Invite your family.** In **Settings → Users**, add an account for each
person (role *User*) and tell them their name and password. They only chat;
models and settings stay yours.

### How your family connects

- They must be on the **same Wi-Fi** (or network) as the machine running AI
  Hub.
- On a phone, they **scan the QR code** in Settings → Users with the camera,
  or open the address shown next to it, and sign in. *Add to Home Screen*
  (Safari) or *Install app* (Chrome) makes it an app.
- **Keep the machine on.** On a Mac, set it never to sleep while plugged in
  (System Settings → Energy, or Battery → Options): AI Hub stops answering
  while it sleeps. A Mac starts AI Hub when you log in; a Linux PC at boot.
- From outside the home, only `/v1` can be opened to the internet, through
  Tailscale ([api](docs/guide/api.md#on-the-internet-tailscale-funnel)); the
  chat stays at home.

### When something doesn't work

| Problem | What to do |
|---|---|
| A phone can't open the page | It must be on the same Wi-Fi. On Linux, open the port in the firewall (`sudo ufw allow 8080/tcp`). On a Mac, allow AI Hub when macOS asks about incoming connections. |
| Port 8080 is taken | Another program uses it. Change the port in Settings → Network and internet (or `manager_port` in `config.yaml`) and restart AI Hub. |
| A model doesn't load | Its log on the Instances page says why. "out of memory": pick a smaller model or quant, or lower its context. "not found": check the repository name on the Models page. |
| Start with Docker fails | Docker isn't running or isn't installed: start Docker Desktop (Mac), or `sudo systemctl start docker` and add AI Hub's account to the `docker` group (Linux). |
| A forgotten password | Linux: `sudo -u <service user> ai-hub -config /etc/ai-hub/config.yaml -set-password NAME`; macOS: `"$HOME/Library/Application Support/AI Hub/ai-hub" -config "$HOME/Library/Application Support/AI Hub/config.yaml" -set-password NAME` |

More in [INSTALL's troubleshooting](docs/INSTALL.md#11-troubleshooting).

| | |
|---|---|
| Upgrade | `git pull`, then `bash install.sh` again: it rebuilds and restarts. Admins see a bar when a new version is out (red for a security fix) |
| Remove | `bash install.sh --uninstall` stops AI Hub and removes it from startup; your chats, accounts and config stay ([everything else](docs/INSTALL.md#10-uninstalling)) |

Installing on Linux step by step (the GPU driver, llama.cpp, the add-ons),
backups (Settings → Backup), moving to a new machine, updating and uninstalling:
[docs/INSTALL.md](docs/INSTALL.md).

### Cloud models (optional)

To chat with large cloud models next to your own:

1. Sign up at **[app.tokenetic.ai](https://app.tokenetic.ai/)**.
2. Create an API key there (you can give it a spending limit).
3. In AI Hub, open the cloud button in the top bar, paste the key and press
   **Connect**.

The cloud models then show up in the chat's model list, marked with a cloud.
At first only admins can use them; you choose which family members may, which
models, and how many tokens. Chats on your own models never leave your
machine. More in the [cloud guide](docs/guide/cloud.md).

### Apache Tika and SearXNG (optional)

Two features use programs that run next to AI Hub, not inside it. You need
to run them for these features to work:

| Program | What it gives | Where to turn it on |
|---|---|---|
| [Apache Tika](https://tika.apache.org/) | Reading old Word and PowerPoint files, email, EPUB, archives and scanned PDFs (OCR) for every model | Settings → Add-ons → Apache Tika |
| [SearXNG](https://docs.searxng.org/) | Web search in the chat (it asks Google, Bing, DuckDuckGo, Brave and others) | Settings → Web tools → Web search |

With [Docker](https://docs.docker.com/get-started/get-docker/) installed, press
**Start with Docker** in that card: AI Hub downloads the program, starts it
on this machine and turns the feature on. Or start them yourself with the
compose file in this repository:

```bash
docker compose -f deploy/docker-compose.yml up -d tika
SEARXNG_SECRET=$(openssl rand -hex 32) docker compose -f deploy/docker-compose.yml up -d searxng
```

and set their addresses in Settings (`http://127.0.0.1:9998` and
`http://127.0.0.1:8888`). More in the
[web tools guide](docs/guide/web-tools.md#tika-and-searxng-in-docker).

### Without installing

```bash
go build -o ai-hub ./cmd/ai-hub
./ai-hub
```

Or take a ready-built `ai-hub` for macOS or Linux (amd64 or arm64) from the
repository's GitHub Releases, check it against the release's `SHA256SUMS`
(`sha256sum -c --ignore-missing SHA256SUMS`; on a Mac
`shasum -a 256 -c --ignore-missing SHA256SUMS`), unpack it and run it the same way. Settings →
About and `ai-hub -version` say which version runs.

On its first start AI Hub writes `config.yaml` for this machine (it finds
`llama-server` and picks Metal, CUDA, ROCm or Vulkan), and the page at
`http://localhost:8080/` (or `http://<server-ip>:8080/` from another machine)
asks you to create the admin account.

To write the config yourself, the smallest useful `config.yaml` is:

```yaml
server_bin: /usr/local/bin/llama-server   # your llama.cpp binary
manager_port: 8080
gpu_backend: vulkan                       # vulkan, cuda, rocm, rocm_rocr, metal
instances:
  - name: my-model
    label: Assistant                      # the name everyone sees in the chat
    model: /path/to/model.gguf            # a local file or a Hugging Face id (owner/repo)
    port: 9090
    gpu_ids: [0]
    load: always                          # start with AI Hub, so it's ready after a reboot
```

Models, instances and most settings can then be changed in the web UI.
[`example.config.yaml`](example.config.yaml) lists every key with a comment.

## Configuration

Everything is set in the page, under **Settings**; nobody has to edit
`config.yaml` (it is still the file the settings live in, and you may edit it
by hand and restart). Settings shows the everyday sections; the **Advanced**
switch at the top shows the technical ones.

| Settings section | What is set there |
|---|---|
| Chat | General system prompt, sampling, read-aloud voice, the model for new chats |
| Users | Accounts, and the address and QR code to give your family |
| Add-ons | Docs projects, Apache Tika, the image reader, the prompt enhancer, image generation, read aloud |
| Web tools | Web search through SearXNG, and reading pages |
| OpenAI API | Keys for `/v1`, with per-key models, limits and expiry; the fallback model |
| Network and internet | The port, more names for this machine, web pages allowed to call `/v1`, `/v1` on the internet through Tailscale Funnel |
| MCP servers | Programs and services whose tools the chat can use |
| System (Advanced) | The `llama-server` program, more model folders, the Tokenetic AI Cloud's address, secrets, health checks |
| Supervisor, GPU backend, Server defaults, Load on request, Keep models in RAM (Advanced) | How models are started, restarted, loaded and kept |
| Config file (Advanced) | Export and import `config.yaml` |
| Backup | Download a backup (asks for your password), and a nightly backup into a folder |
| About | The version, and **Tell me when a new version is out** (on by default; applies at once) |

Models and instances are set on the **Models** and **Instances** pages.

Changes to add-ons, web tools, network, MCP servers and the system apply after
a restart: a bar at the top offers **Restart AI Hub**, which stops the models
and starts everything again (the page reloads by itself). A change that makes
AI Hub run another program (`llama-server`, `sd-server`, an MCP server,
Tailscale), starts one with other extra arguments, or lets more of the network
or the internet in asks for your password again, and a program must be an
executable file on the machine. So do adding an admin, changing a role,
setting someone else's password and removing an admin, in Users.

Extra arguments (in Settings, an instance, an add-on or an imported file) may
not hold flags that would let a model program run commands, read or write
files, serve a folder, download files or connect to other machines, such as
`--tools`, `--path`, `--log-file`, `--rpc` or `-hf`. AI Hub refuses them,
and won't start with a `config.yaml` that has them. `--mmproj-url` and
`--model-url` may only name a `https://huggingface.co/` address.

**Secrets** (an MCP server's token, SearXNG's secret) are set in System,
Secrets. They are kept in `secrets.json` next to `config.yaml`, readable only
by AI Hub's user, never shown again and never exported; MCP servers use them
as `${NAME}`. Environment variables still work too. `/v1` API keys show whole
only until they're saved, and the config export has them shortened (see
[API keys](docs/guide/api.md)).

Command-line flags:

| Flag | |
|---|---|
| `-config PATH` | The config file (default `config.yaml`) |
| `-chat-db PATH` | The chat and accounts database (default `chats.db` next to the config) |
| `-set-password NAME` | Set an account's password from stdin and exit |
| `-backup FILE` | Back up accounts, chats, settings, secrets and Docs to FILE while AI Hub runs, and exit |
| `-restore FILE`, `-restore-check FILE` | Restore a backup (AI Hub stopped; the files there are kept, renamed), or only check it, and exit |
| `-version` | Print the version (and the commit it was built from) and exit |

Default ports: AI Hub on 8080; your instances on the ports you give
them; the optional service models on 9095–9131, bound to `127.0.0.1` where
they have no auth of their own.

## Security in short

AI Hub is made to be shared on a **trusted network**.

- **Nothing works until the admin account exists.** On the first start the
  page only asks for it, and `/v1` answers 503 (its health check aside), so
  nobody on your network is an admin, or uses the models, by accident.
  Then everyone signs in, and a *user* (a family member) sees only the chat.
- **The page and `/v1` listen on all interfaces; the models don't.** `host`,
  where the `llama-server` instances listen, is `127.0.0.1` by default, so the
  network reaches them only through AI Hub. Setting another address asks for
  your password.
- **Browsers are checked.** Cross-site requests are refused by an `Origin`
  check, and requests for a `Host` that isn't an IP address, `localhost`, this
  machine's name or in `allowed_hosts` are refused (DNS rebinding).
- **`/v1` has its own keys.** With none set, `/v1` accepts anything from your
  network and nothing from the internet.
- **Model and tool output is untrusted.** Replies are escaped before they are
  formatted, and each link is built once from its escaped parts; the page's
  Content-Security-Policy runs scripts only from AI Hub's own files, so even
  HTML that got into a reply couldn't run. Web pages, documents and tool
  results are marked as untrusted for the model; `fetch_url` can't reach
  private addresses unless you list them, and neither can the crawler's
  browser: every request it makes goes through a proxy inside AI Hub with
  the same check. AI Hub drives Chrome through pipes, not a network port, so
  no other program can, and Chrome gets none of AI Hub's secrets.
- **Risky settings ask for your password again:** another program or other
  extra arguments for one, more of the network or the internet let in (the
  models' `host` included), a new `/v1` API key, and account changes that
  make or remove an admin.

Details: [users](docs/guide/users.md), [API keys](docs/guide/api.md),
[web tools](docs/guide/web-tools.md).

## Hardware

Linux with AMD (ROCm or Vulkan), NVIDIA (CUDA) or other Vulkan GPUs, and
macOS on Apple silicon (Metal). One GPU is enough; with several, each model
runs on the ones you pick. GPU statistics come from `rocm-smi`, `nvidia-smi`
or `ioreg`. Windows isn't supported.

## Development

```bash
go build ./...
go vet ./...
go test ./...
go test -race ./...
```

| Folder | |
|---|---|
| `cmd/ai-hub` | `main` |
| `internal/` | The code, one package per area (`supervisor`, `chat`, `docs`, `openaiapi`, `webtools`, `mcp`, `config`, `store`…) |
| `ui/` | The web UI: plain HTML, CSS and JavaScript, no build step |
| `docs/guide/` | A page per feature |
| `docs/INSTALL.md` | Installing on Linux, backups, updating, uninstalling |
| `deploy/` | The Docker setup for Tika and SearXNG |
| `.github/` | CI (`ci.yml`), releases from `v*` tags (`release.yml`), issue forms |

Tests use fakes for `llama-server`, `sd-server`, the voice server, Tailscale,
MCP servers and SearXNG, so they need no GPU and no network.

Bug reports and ideas are welcome as GitHub issues (the forms ask for what
helps); pull requests aren't accepted for now ([contributing](CONTRIBUTING.md)).
Report security problems by email, not in an issue: see
[SECURITY.md](SECURITY.md). Please follow the
[code of conduct](CODE_OF_CONDUCT.md).

## AI Hub Enterprise

Want AI Hub in your company? **AI Hub Enterprise** is AI Hub for businesses,
from the team that builds it:

- a commercial licence, to use it at work and in your products;
- what a company needs on top of the home edition, such as sign-in with your
  company accounts (SSO), and organizations and teams kept apart;
- help setting it up on your own servers, and support from Tokenetic.

Write to
[support@tokenetic.ai](mailto:support@tokenetic.ai?subject=AI%20Hub%20Enterprise)
to talk about it.

## About Tokenetic AI

AI Hub is made by [Tokenetic AI](https://tokenetic.ai), in Vancouver, Canada.
Tokenetic takes AI from analysis to production: it maps business processes,
selects and evaluates the right models, builds the training data,
fine-tunes, benchmarks and deploys them on infrastructure you control.

- **[Tokenetic AI Cloud](https://app.tokenetic.ai/)**: large models with one
  API key, in AI Hub's chat or in your own apps.
- **[AI Hub Enterprise](#ai-hub-enterprise)**: AI Hub for companies.
- **AI for your business**: from choosing the right model to fine-tuning it
  and running it on your own servers. Write to
  [support@tokenetic.ai](mailto:support@tokenetic.ai).

Follow Tokenetic: [website](https://tokenetic.ai) ·
[GitHub](https://github.com/tokenetic-ai) ·
[Hugging Face](https://huggingface.co/Tokenetic-AI) ·
[X](https://x.com/tokenetic_ai)

## License

AI Hub is free for noncommercial use under the
[PolyForm Noncommercial License 1.0.0](LICENSE.md): at home and for personal
projects, study and research, and by charities, schools, public research and
government organizations. Any commercial use, such as running it for a
business or as part of a paid product or service, needs a commercial licence
from Tokenetic AI: see [AI Hub Enterprise](#ai-hub-enterprise), or write to
[support@tokenetic.ai](mailto:support@tokenetic.ai).

AI Hub includes open-source software that keeps its own licences: see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
