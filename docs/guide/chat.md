# Chat

Talk with your AI like in any chat app. Conversations are saved and can be
sorted into folders, a reply keeps going if you close the tab, and you can
attach files and pictures. This page covers the chat history, folders,
formulas and diagrams, chat settings, speaking instead of typing, attached
files and documents (Tika), and the image reader.

## Chat history

The Chat page keeps every conversation in SQLite, in `chats.db` next to the
config file (override with `-chat-db /path/to/chats.db`). Replies are generated
by the server, so they keep going and are saved when a browser tab closes or a
phone locks; reopening the chat picks the stream back up. With accounts, each
person sees only their own chats; without, everyone shares one history. The
same database holds the accounts, so if it can't be opened the page only says
so (the log says why) and `/v1` keeps working.

**Folders** group chats in the history. Make one with the folder button next to
the search box, or with **Move to folder → New folder…** in a chat's menu; the
same menu moves a chat into a folder or (**Remove from folder**) back out. A
chat is in at most one folder. Folders come first in the history, each with its
chat count; click one to open or close it (the browser remembers which are
open). Inside a folder, pinned chats come first, then the newest. A folder's
menu starts a **New chat here**, renames it or deletes it; deleting a folder
that holds chats asks whether to move them out to the chat list or delete them
with it. On a computer you can also drag a chat onto a folder (or out of it to
the chat list) and drag folders to reorder them; on a phone use the menus.
Search looks through every chat and shows each result's folder. Folders are
private like chats: each account has its own, at most 200, names up to 80
characters and different from each other.

Replies show formulas and diagrams. Math in `$$…$$`, `\[…\]`, `\(…\)` or
`$…$` is drawn with [KaTeX](https://katex.org) 0.19.1; a `$` counts as math only
when it can't be a price, so "$5 and $10" stays text, and a formula that
doesn't parse shows as written. ```` ```mermaid ```` code blocks become
[Mermaid](https://mermaid.js.org) 12.3.0 diagrams once the reply is finished,
with a Code button to see the source; a block that isn't a valid diagram stays
code. Diagrams need Safari 17.4 or newer on iPhones and Macs (any current
Chrome, Edge or Firefox works); older browsers show the code. Both libraries
are built in (`ui/static/vendor/`) and load only when a reply needs them. Read
aloud says simple inline math in words ("pi r squared") and "formula" for the
rest, and the Markdown export keeps the source.

## Chat settings

There are two levels:

- **Settings → Chat** holds the general settings for every chat: a general
  system prompt, sampling (temperature, top P, min P, top K, repeat penalty),
  a reply limit, and the read-aloud voice and language. They are saved in
  `config.yaml` (the `chat` section) and apply to every chat, old and new,
  from its next message on.
- **Chat settings** (the panel beside a chat) are for that chat only. A field
  left empty follows the general setting, shown greyed as a placeholder. Edits
  wait until you press **Apply**; **Discard** drops them, and **Reset** clears
  the chat's own sampling values. A message can't be sent while changes are
  waiting, so none goes out with settings you didn't mean. Nothing needs
  restarting: every message sends the whole conversation with the current
  settings. To redo the last answer with them, use its regenerate button.

The general system prompt comes first, then the chat's own prompt; a chat can
switch the general one off. A sampling value set in neither place isn't sent,
so the instance's own applies: llama-server's default, or the flag in its
arguments (`--temp`, `--top-p`, `--min-p`, `--top-k`, `--repeat-penalty`). The
chat panel shows that value too (from the instance's `/props`). The general
settings are for the chat page only; apps using `/v1` send their own.

```yaml
chat:
  system_prompt: Answer in the language of the question. Be concise.
  temperature: 0.7
  max_tokens: 4096        # 0 or unset: no limit
  voice: lfm3-audio|female  # instance|voice; unset: the first available
  voice_lang: en            # unset: the reply's language
```

Before this version, the chat page saved its default sampling values (temperature
0.7, top P 0.95, min P 0.05, top K 40, repeat penalty 1.0, an empty prompt) into
every chat. On the first start, those defaults are removed from stored chats
(chat schema v7), so the chats follow the general settings; values someone
changed stay the chat's own. To keep the old numbers everywhere, enter them
under Settings → Chat.

## Speak instead of typing

When a model on this machine can hear speech, the message box gets a
**microphone** button. Tap it, speak, and tap it again: your words appear in
the box, to check and send. The recording is turned into text by that model,
on this machine; it never goes to a cloud model. A recording stops by itself
after two minutes, and the **×** next to the timer throws it away.

**A model that hears** is a llama-server model with an audio projector
(`mmproj`), such as Voxtral Mini 3B (`ggml-org/Voxtral-Mini-3B-2507-GGUF`) or
Qwen2.5-Omni 3B or 7B, added on the Models and Instances pages like any
other. AI Hub uses the fallback model first if it hears, then the other
models in order; one that is loaded on request wakes up for it. The button
shows only while such a model exists.

**Read replies aloud (talk mode).** With read aloud set up (see
[Text to speech](speech.md)), a speaker button appears next to the
microphone. Turned on, a spoken message is sent at once (when the box was
empty), and its reply is read aloud when it's done: a conversation without
the keyboard. The switch is kept in this browser.

**Phones and HTTPS.** Browsers let a page record from the microphone only
over HTTPS or on the machine itself (`localhost`). A phone that opens AI Hub
at `http://<server-ip>:8080` can't record live, so the microphone opens the
phone's own recorder instead (on Android, the sound recorder app; an iPhone
may offer only its files): record, finish, and the words appear the same
way. Any recording the browser can play works; the page turns it into the
format the model wants, so the server needs no ffmpeg for this.

## Files and documents in the chat

The paperclip (or drag and drop, or paste) attaches up to 8 files per message:

- **Images** (PNG, JPEG, GIF, WebP, up to 10 MB) go to models with a vision
  projector (`mmproj`). llama-server can't decode WebP, so the browser turns
  WebP into PNG when you attach it. With the [image reader](#image-reader) on, models
  without one get a description of the image instead.
- **Text files** (code, logs, CSV, Markdown...) in UTF-8 or UTF-16. Over 2 MB,
  only the first 2 MB is sent.
- **Documents** up to 32 MB. The model gets their text (at most 2 MB of it),
  with headings, tables, and page, slide and sheet markers where the format has
  them. The chat keeps the original file too: click it to download it, or
  click "Text" to see exactly what the model read.

Who reads a document:

| | Formats |
|---|---|
| The browser, always available | PDF, Word `.docx`, PowerPoint `.pptx`, Excel `.xlsx` `.xls` `.xlsb`, LibreOffice `.odt` `.ods` `.odp`, RTF |
| [Apache Tika](https://tika.apache.org), if set up | all of the above, plus old Word and PowerPoint (`.doc`, `.ppt`), Outlook `.msg`, `.eml`, EPUB, ZIP and other archives, text in other encodings (Windows-1251, Latin-1...) and many more |

A PDF without text (a scan) is sent as page images when the instance has a
vision projector, or when the image reader is on (it then describes each page).
With Tika's `-full` image, Tika reads scans with OCR instead, for any model; its
OCR knows English, German, French, Italian, Spanish and Japanese.

The chip on each attached file shows its approximate size in tokens and warns
when the files won't fit the instance's context; llama-server refuses a
message that doesn't fit.

Each person's chats keep at most 2 GB of files together (attachments and
pictures made in them), so one person can't fill the disk. An admin changes
this in Settings → Chat → *Files each person may keep* (`chat.max_files_mb`).
When it's full, a message with files is refused until that person deletes
chats with files they don't need; messages without files still go.

### Setting up Tika

Tika runs on the AI Hub machine (users' browsers need nothing). The easiest
way: **Settings → Add-ons → Apache Tika → Start with Docker**, then Restart
AI Hub when the bar asks ([details](web-tools.md#tika-and-searxng-in-docker)).
By hand: `docker compose -f deploy/docker-compose.yml up -d tika` from the AI
Hub folder (it runs Apache Tika's full image, with OCR, read-only, with 2 GB),
then turn it on in Settings, Add-ons, Apache Tika, at
`http://127.0.0.1:9998`. In `config.yaml` it is:

```yaml
tika:
  enabled: true
  url: http://127.0.0.1:9998
  # timeout: 2m              # per document; OCR of long scans needs more
```

Settings → Add-ons shows whether Tika answers. If it stops answering, the
browser reads the formats it knows, so the chat keeps working; others are
refused with a message until Tika is back. PowerPoint `.pptx` files are always
read by the browser first, because Tika can jumble their slide order.

Notes:

- Tika 4.x needs about 2 GB of memory: with less, it warns that its parser
  processes can run out of memory. `apache/tika:3.3.3.0` works in 1 GB.
  AI Hub works with Tika 3.3 and newer.
- Keep Tika on `127.0.0.1`: it has no login. To share one Tika between several
  AI Hub machines, publish it on the LAN instead and point each
  `tika.url` at it.
- Keep the image updated. Tika parses untrusted files, and old versions have
  known flaws (CVE-2025-66516, a crafted PDF reading files, is fixed since 3.2.2).
- Tika is set in Settings, Add-ons (only admins see it); it applies after
  Restart AI Hub.
- AI Hub sends Tika only the file and its extension, never the
  original file name, and never follows redirects or environment proxies.

### Image reader

A model without a vision projector can't see images. The image reader is a
small vision model that AI Hub runs as one more instance,
`image-reader`: it writes out an attached image's text (tables as Markdown),
then describes what the image shows, and models that can't see get that
description with the message. Models with a vision projector still get the
image itself. Turn it on in Settings, Add-ons, Image reader, and restart AI Hub when the bar asks. In `config.yaml` it is:

```yaml
image_recognition:
  enabled: true
  model: qwen3.5-4b      # the default; or qwen3.5-2b, qwen3.5-4b-heretic
  gpu_ids: [0]           # the default
  # port: 9095           # the default; must not be an instance's port
```

| `model` | Download | VRAM | Notes |
|---|---|---|---|
| `qwen3.5-4b` (default) | 3.4 GB | about 4.5 GB | `unsloth/Qwen3.5-4B-GGUF:Q4_K_M`, the stock model; better published scores than the 2B on documents and on questions about charts |
| `qwen3.5-2b` | 2.0 GB | about 3 GB | `unsloth/Qwen3.5-2B-GGUF:Q4_K_M`, the stock model, about 1.5 times faster; read an invoice, a chart, handwriting and a photo exactly in our tests |
| `qwen3.5-4b-heretic` | 3.5 GB | about 4.5 GB | `darrellbest/Qwen3.5-4B-Heretic-GGUF:Q4_K_M`: Qwen3.5-4B with its refusals removed by [Heretic](https://github.com/p-e-w/heretic) (6/100 refusals instead of 99/100, KL divergence 0.022 on its card). It describes any image and enhances any prompt, whatever it shows or asks for, so it isn't for a family's machine; pick it only knowing that. F16 projector only |

The stock models refuse some images and prompts, as most chat models do.

Any other vision model works too: `owner/repo:QUANT` (llama-server downloads
its `mmproj` with it), or a local `.gguf` with `"--mmproj", "/path/mmproj.gguf"`
in `image_recognition.extra_args`. The first start downloads the model; the
instance shows as starting until then.

How it works:

- An image attached while the chat's model can't see is described right away
  (the chip says "Reading with image-reader"). Images attached earlier, or
  while a model that sees was picked, are described when a message goes to a
  model that can't see; the reply shows "image-reader is reading..." meanwhile.
- Each description is saved with the image, so it is made once. In a sent
  message, "Text" on an image shows the description.
- A scanned PDF becomes page images that the reader describes.
- The instance starts with AI Hub, shows on the Instances page and in
  the GPU strip, and can be stopped and started there. It can't be edited or
  deleted from the UI.
- The reader starts with `--image-min-tokens 256`: below that, small images
  (an icon, one line of text) made Qwen3.5 2B invent things that weren't
  there. An `--image-min-tokens` in `image_recognition.extra_args` replaces it.
- llama-server picks which projector file to download with the model (the
  log line "loaded multimodal model" names it). With the stock (unsloth)
  presets, recent builds take `mmproj-BF16.gguf`, which older GPUs without
  BF16 support run slowly; pin the F16 one there:
  `extra_args: ["--mmproj-url", "https://huggingface.co/unsloth/Qwen3.5-4B-GGUF/resolve/main/mmproj-F16.gguf"]`
  (`--mmproj-url` takes only `https://huggingface.co/` addresses).
- The Heretic preset's chat template thinks unless told not to (the stock
  ones don't).
  The reader and the prompt enhancer always ask for no thinking; a `/v1`
  client that talks to `image-reader` directly should send
  `"chat_template_kwargs": {"enable_thinking": false}` for quick answers.
- The image reader is set in Settings, Add-ons, and applies after Restart AI
  Hub. Its `extra_args` (in the file) are its own: the global `extra_args`
  don't apply to it.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
