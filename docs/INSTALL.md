# Install AI Hub on Linux

This guide sets AI Hub up as a service on a Linux PC: the GPU driver,
llama.cpp's `llama-server`, AI Hub itself, the first start, and the optional
add-ons. It also covers backups, moving to a new machine, updating and
uninstalling. On a Mac, the [README](../README.md#quick-start) is all you need
(`brew install go llama.cpp`, then `bash install.sh`).

1. [What you need](#1-what-you-need)
2. [The GPU driver](#2-the-gpu-driver)
3. [llama-server](#3-llama-server)
4. [AI Hub](#4-ai-hub)
5. [The first start](#5-the-first-start)
6. [Optional add-ons](#6-optional-add-ons)
7. [Backups](#7-backups)
8. [Moving to a new machine](#8-moving-to-a-new-machine)
9. [Updating](#9-updating)
10. [Uninstalling](#10-uninstalling)
11. [Troubleshooting](#11-troubleshooting)

## 1. What you need

- **Linux with systemd**, on x86-64 or arm64. Ubuntu 22.04 or 24.04 is the
  easiest; Debian, Fedora and others work with their own package names.
- **A GPU with enough memory** for the models you want: NVIDIA (CUDA), AMD
  (ROCm or Vulkan), or any GPU with a Vulkan driver (Intel too). A model
  needs about its file size in GPU memory, plus 1 to 3 GB for its context.
  Without a GPU, small models run on the CPU, slowly.
- **Go 1.26.11 or newer**, `git` and `sudo`, to build and install AI Hub.
  An older Go, from 1.21 on, works too: it fetches 1.26.11 by itself on the
  first build, which needs internet.
- **Docker**, only if you want Apache Tika (old Office files, scans) or
  SearXNG (web search) started from Settings.
- **Google Chrome or Chromium**, only if you turn on the crawler's browser
  (Settings → Web tools): Google Chrome's `.deb` or `.rpm` from
  google.com/chrome, or your distribution's `chromium` (on ARM, the
  distribution's). AI Hub finds it by itself; without one, Settings can
  download Google's Chrome for Testing for it (not on ARM).

## 2. The GPU driver

- **NVIDIA**: the driver from your distribution (`sudo ubuntu-drivers
  install` on Ubuntu), then reboot. `nvidia-smi` lists the card. Building
  llama.cpp for CUDA also needs the CUDA toolkit (`nvidia-cuda-toolkit`, or
  NVIDIA's own packages for a newer one).
- **AMD with ROCm**: AMD's `amdgpu-install` package for your Ubuntu release,
  from `repo.radeon.com`, then `sudo amdgpu-install --usecase=rocm` and a
  reboot. `rocminfo` and `rocm-smi` list the cards. Recent ROCm releases
  leave out some older cards; Vulkan runs them.
- **Vulkan** (AMD, Intel, NVIDIA): `sudo apt install mesa-vulkan-drivers
  vulkan-tools`. `vulkaninfo --summary` lists the GPU.

Let the account AI Hub will run as use the GPU, then log out and back in:

```bash
sudo usermod -aG render,video "$USER"
```

The dashboard reads GPU load, memory and temperature from `nvidia-smi` or
`rocm-smi`.

## 3. llama-server

`llama-server`, from [llama.cpp](https://github.com/ggml-org/llama.cpp), runs
the chat models (and the image reader, two of the voices and Docs search).
Get a recent one, either way:

**A release.** Download the build for your system and GPU from
[llama.cpp's releases](https://github.com/ggml-org/llama.cpp/releases) and
unpack it so the program is at `~/llama.cpp/build/bin/llama-server`, or
anywhere on `PATH`.

**Or build it** (it takes a few minutes):

```bash
sudo apt install -y build-essential cmake git libcurl4-openssl-dev
git clone https://github.com/ggml-org/llama.cpp ~/llama.cpp
cd ~/llama.cpp
cmake -B build -DGGML_CUDA=ON        # NVIDIA
# cmake -B build -DGGML_VULKAN=ON    # Vulkan (needs libvulkan-dev and glslc)
# cmake -B build -DGGML_HIP=ON -DGPU_TARGETS=<your card, e.g. gfx1100>   # AMD with ROCm
# cmake -B build                     # CPU only
cmake --build build --config Release -j
build/bin/llama-server --version
```

AI Hub finds `llama-server` on `PATH`, in `/usr/local/bin` or `/usr/bin`, and
in `build/bin` under `~/llama.cpp`, `~/workspace/llama.cpp` or
`/opt/llama.cpp`. Anywhere else, pick it in Settings → System (with
**Advanced** on).

A few features need a recent build: the voices `qwen3-tts` and `lfm3-audio`
need llama.cpp v0.8.0 (b11960) or newer, and the exact VRAM check b11930 or
newer. Build from a full `git clone` (not a shallow one), so `llama-server
--version` reports the real build number, and keep `llama-fit-params` next to
`llama-server` (both land in `build/bin`). llama.cpp b10875 removed
`--no-mmap`, `--mlock`, `--mmap` and `--direct-io`: use the load mode in
Settings instead ([guide](guide/loading.md)).

## 4. AI Hub

Install Go from <https://go.dev/dl/> if your distribution's is older than
1.21 (from 1.21 on, Go fetches the 1.26.11 that AI Hub needs by itself), for
example:

```bash
curl -LO https://go.dev/dl/go1.26.11.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.26.11.linux-amd64.tar.gz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.profile && . ~/.profile
```

Then, as the account AI Hub should run as (not root):

```bash
git clone https://github.com/tokenetic-ai/ai-hub ~/ai-hub
cd ~/ai-hub
bash install.sh
```

The installer builds AI Hub, then (asking for `sudo`):

| | |
|---|---|
| Program | `/usr/local/bin/ai-hub` |
| Settings and data | `/etc/ai-hub/`, owned by your account |
| Service | `ai-hub` (systemd), running as your account, started now and at every boot |
| Log | `journalctl -u ai-hub -f` |

It prints the address to open. If it can't find `llama-server`, it says how
to get it. On its first start AI Hub writes `/etc/ai-hub/config.yaml` for
this machine (the `llama-server` it found, and CUDA, ROCm or Vulkan); almost
everything in it can be changed in the page.
[`example.config.yaml`](../example.config.yaml) documents every key.

## 5. The first start

Open `http://<this machine>:8080/` from any device at home. The page asks for
one thing: **create the admin account**. Until it exists AI Hub answers
nothing else. On a machine without a browser, set it from the command line
instead (it asks for the password twice):

```bash
sudo -u "$USER" ai-hub -config /etc/ai-hub/config.yaml -set-password admin
```

Then:

1. **Models**: download a model.
2. **Instances**: add it, give it a name for the chat (*Assistant*), and
   pick **Always on**.
3. **Settings → Users**: add an account for each person and show them the QR
   code. On the same Wi-Fi, they scan it and sign in; on a phone, *Add to
   Home Screen* makes it an app.

AI Hub uses port 8080 (the page and `/v1`); its models listen only on this
machine (9090 and up for the ones you add; 9095–9131 for the add-ons).

## 6. Optional add-ons

All of these are turned on in **Settings → Add-ons** (or Web tools, Network
and internet, MCP servers) and apply after **Restart AI Hub**.

**Image generation** runs stable-diffusion.cpp's `sd-server`. Build it with
the same backend as llama-server:

```bash
git clone --recursive https://github.com/leejet/stable-diffusion.cpp ~/stable-diffusion.cpp
cd ~/stable-diffusion.cpp
cmake -B build -DSD_CUDA=ON          # or -DSD_VULKAN=ON, or -DSD_HIPBLAS=ON -DGPU_TARGETS=<your card>
cmake --build build --config Release -j   # sd-server lands in build/bin
```

Then pick `build/bin/sd-server` and the models in Settings → Add-ons → Image
generation ([guide](guide/images.md)).

**Read aloud** ([guide](guide/speech.md)): `qwen3-tts` and `lfm3-audio` run in
llama-server. `ming3-tts` needs [audio.cpp](https://github.com/0xShug0/audio.cpp)'s
`audiocpp_server`; build it with its `scripts/build_linux.sh` for your
backend. MP3, Opus and other formats, and transcribing them, need ffmpeg:
`sudo apt install -y ffmpeg`.

**Apache Tika** (old Office files, email, EPUB, archives, scans) and
**SearXNG** (web search) run in Docker. Install Docker, let AI Hub's account
use it, and restart AI Hub:

```bash
sudo usermod -aG docker "$USER"
sudo systemctl restart ai-hub
```

Then press **Start with Docker** in Settings → Add-ons → Apache Tika and
Settings → Web tools → Web search ([guide](guide/web-tools.md)). Both listen
only on this machine.

**`/v1` on the internet** goes through Tailscale Funnel
([guide](guide/api.md#on-the-internet-tailscale-funnel)):

```bash
curl -fsSL https://tailscale.com/install.sh | sh
sudo tailscale up
sudo tailscale set --operator="$USER"    # without it Settings shows "Access denied"
```

Then turn it on in Settings → Network and internet. It needs at least one API
key.

**MCP servers** run with `npx` or `uvx` need Node.js or uv installed
system-wide, so the service finds them (a Node from nvm in your home isn't on
its `PATH`):

```bash
sudo apt install -y nodejs npm
curl -LsSf https://astral.sh/uv/install.sh | sudo env UV_INSTALL_DIR=/usr/local/bin sh
```

**Docs search models** (search by meaning) are downloaded by AI Hub when you
pick them in Settings → Add-ons → Documents ([guide](guide/docs.md)).

## 7. Backups

| What | Where | Keep it? |
|---|---|---|
| **Settings** | `/etc/ai-hub/config.yaml` | **Yes** |
| **Secrets** set in Settings (MCP tokens, SearXNG's) | `/etc/ai-hub/secrets.json` | **Yes** |
| **Accounts, chats, attachments, API usage, statistics** | `/etc/ai-hub/chats.db` (and `chats.db-wal`) | **Yes** |
| **Documents in Docs projects** | `/etc/ai-hub/project-files/` | **Yes**, with `chats.db` |
| Docs search index | `/etc/ai-hub/rag.db` | Optional: rebuilt without it, which re-embeds every passage |
| **Your own LoRAs and voice recordings** | wherever their settings point | **Yes** |
| Model files | `~/.cache/huggingface/` (and `~/.cache/llama.cpp/`) of AI Hub's account | Optional: they download again |
| Tika and SearXNG | Docker | No: press Start with Docker again |
| AI Hub, llama-server, sd-server | their programs | No: install again |

AI Hub backs up everything marked **Yes** above except LoRAs and voice
recordings (plus SearXNG's `settings.yml`, and the search index unless you
leave it out) into one `.tar.gz`, while it keeps running:

- **Settings → Backup → Download backup** asks for your password and
  downloads it. It holds everyone's passwords (scrambled), the secrets and
  the API keys: keep it somewhere safe.
- **Back up every night** (same place, off until you turn it on) writes one
  into a folder each day at the time you pick, keeping the newest 7 (or as
  many as you set). The default folder is `backups` next to `config.yaml`;
  another disk is safer. **Back up now** makes one there at once.
- **From the command line**, as AI Hub's account:

  ```bash
  sudo -u ai-hub ai-hub -config /etc/ai-hub/config.yaml -backup ~/ai-hub-backup.tar.gz
  ```

Each backup lists its files with their SHA-256 in a `manifest.json` inside,
so a damaged or cut-short file is caught before anything is restored.

Settings → Config file → **Export** downloads `config.yaml` with the API keys
shortened, for sharing or comparing; a backup needs the real one.

**By hand** (without AI Hub's help): stop AI Hub while you copy, so
`chats.db` and its `-wal` file match (`sudo systemctl stop ai-hub`, then
`sudo tar -C /etc -czf ~/ai-hub-backup.tar.gz ai-hub`, then start it), or
copy the database with SQLite while it runs:
`sqlite3 /etc/ai-hub/chats.db ".backup '$HOME/chats.db'"`.

## 8. Moving to a new machine

1. On the new machine, do steps 2 to 4 (driver, llama-server, AI Hub), but
   don't create the admin account.
2. Restore the backup as AI Hub's account, with AI Hub stopped (`-restore`
   refuses while it runs). `-restore-check` first is a dry run that only
   checks the file:

   ```bash
   sudo systemctl stop ai-hub
   sudo -u ai-hub ai-hub -config /etc/ai-hub/config.yaml -restore-check ~/ai-hub-backup.tar.gz
   sudo -u ai-hub ai-hub -config /etc/ai-hub/config.yaml -restore ~/ai-hub-backup.tar.gz
   sudo systemctl start ai-hub
   ```

   Files already there are never deleted: they are renamed
   `…before-restore-<date>`. (A backup made by hand with `tar` goes back the
   same way: `sudo tar -C /etc -xzf …`, then `sudo chown -R` AI Hub's
   account.)

3. Sign in with your old account. In Settings → System, check the
   `llama-server` path (and in Add-ons, sd-server and audiocpp_server's); on
   the Instances page, check each model's GPU. Copying
   `~/.cache/huggingface/` from the old machine saves downloading the models
   again.

A newer AI Hub upgrades an older `chats.db` on its first start, and an
older AI Hub can't open it afterwards, so keep the backup until the new
machine works. `-restore` refuses a backup from a newer AI Hub, and says
which version made it.

## 9. Updating

```bash
cd ~/ai-hub && git pull && bash install.sh     # rebuilds and restarts AI Hub
```

For llama.cpp, download the new release (or `git pull` and run the
`cmake --build` line again), then **Restart AI Hub** in Settings. Rebuild
sd-server and audio.cpp the same way when you need a newer one. Note the
versions that work before you update, so you can go back.

## 10. Uninstalling

```bash
cd ~/ai-hub && bash install.sh --uninstall
```

This stops AI Hub and removes its service and program. Your settings, chats,
accounts and documents stay in `/etc/ai-hub`. To remove everything else too:

```bash
sudo rm -rf /etc/ai-hub                  # settings, chats, accounts, documents: gone for good
docker compose -p ai-hub down -v         # Tika and SearXNG, with their data
rm -rf ~/.cache/huggingface ~/.cache/llama.cpp   # downloaded models (other programs may share them)
```

On a Mac, `bash install.sh --uninstall` removes the login item and the
program the same way; your data stays in `~/Library/Application Support/AI
Hub` and the log in `~/Library/Logs/AI Hub`. Remove those folders, then the
Docker and model lines above, to remove everything.

## 11. Troubleshooting

- **The page doesn't open from a phone**: the phone must be on the same
  network. If the machine has a firewall, open the port
  (`sudo ufw allow 8080/tcp`). AI Hub's address is printed by the installer
  and shown in Settings → Users.
- **Port 8080 is taken**: another program uses it (`sudo ss -ltnp | grep
  8080`). Change `manager_port` in `/etc/ai-hub/config.yaml` (or Settings →
  Network and internet) and restart.
- **A model doesn't start**: its log on the Instances page shows
  llama-server's own error; `journalctl -u ai-hub` has AI Hub's side.
  "out of memory": use a smaller quant or lower its context.
- **"permission denied" on /dev/kfd or /dev/dri**: AI Hub's account isn't in
  the `render` and `video` groups (§2); restart the service after adding it.
- **The image reader is slow**: on older GPUs without BF16 it may have
  downloaded a BF16 projector; pin the F16 one ([guide](guide/chat.md#image-reader)).
- **The image reader or Enhance refuses** ("I can't help with that"): the
  stock models refuse some images and prompts, as most chat models do.
- **An image model doesn't finish downloading**: its log names the file. A
  download that fails its SHA-256 check is deleted; start the model on the
  Instances page to fetch it again.
- **Docker isn't running** (Start with Docker fails): `sudo systemctl start
  docker`, and check that AI Hub's account is in the `docker` group (§6).
- **Settings shows Funnel "Access denied"**: `sudo tailscale set
  --operator=<AI Hub's account>`.
- **"Signing in is unavailable"**: `chats.db` couldn't be opened;
  `journalctl -u ai-hub` says why (usually the owner or permissions of
  `/etc/ai-hub/chats.db`).
- **A forgotten password**: `sudo -u <AI Hub's account> ai-hub -config
  /etc/ai-hub/config.yaml -set-password NAME` (it works while AI Hub runs).
- **"config.yaml was changed on disk after AI Hub loaded it"** when saving in
  the page: the file was edited by hand while AI Hub ran; restart AI Hub to
  load it.
- **Keep models in RAM says "couldn't lock"** (with *Pin them* on): the
  service needs `LimitMEMLOCK=infinity`, which `install.sh` writes into it.
  Run `bash install.sh` again, or add it with `sudo systemctl edit ai-hub`
  (`[Service]`, then `LimitMEMLOCK=infinity`) and restart.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../README.md#ai-hub-enterprise).
