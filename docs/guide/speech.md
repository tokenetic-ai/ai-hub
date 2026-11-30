# Text to speech

With a voice model, a play button under each chat reply reads it aloud (and
with a model that hears, talk mode reads the replies to spoken messages
aloud by itself: see [Speak instead of typing](chat.md#speak-instead-of-typing)). The
voice and language are set for every chat under Settings → Chat, and can be
changed for one chat under its Chat settings → Read aloud. Other apps can use `POST /v1/audio/speech` (OpenAI style, MP3 by
default with ffmpeg installed, else WAV; see
[OpenAI-compatible API](api.md#openai-compatible-api)) on AI Hub's port, with `"model"` set to the voice model's name;
OpenAI's names (`tts-1`, voice `alloy`...) get the first model and its first
voice.

| `model` | Runs in | Download | VRAM | Voices | Languages | License |
|---|---|---|---|---|---|---|
| `ming3-tts` (default) | audio.cpp | 1.7 GB | about 2 GB | Emma, James (American), Charlotte, George (British) | en, zh, ja, ko, de, fr, es | MIT |
| `qwen3-tts` | llama-server | 2.3 GB | about 3 GB | yours: a 3–20 s recording per voice | en, ru, zh, de, fr, es, it, pt, ja, ko | Apache-2.0 |
| `lfm3-audio` | llama-server | 2.2 GB | about 3 GB | female, male | en, de, fr, es, it, pt, nl, da, sv, fi, pl, tr, el, ar, he, ja, ko, zh | LFM Open License: commercial use only under US$10M revenue |

Each voice model has its own licence, separate from AI Hub's: `lfm3-audio`
allows commercial use only under US$10M revenue; the others are MIT or
Apache-2.0. The column is a summary: read the model's card on Hugging Face
before using its speech in a business.

Ming 3.0 sounds best (as good as ElevenLabs v3 in blind votes),
but it doesn't speak Russian; use
`qwen3-tts` for that. `qwen3-tts` and `lfm3-audio` run in llama-server's
`/tts`, which needs llama.cpp v0.8.0 (b11960) or newer. `ming3-tts` runs in
[audio.cpp](https://github.com/0xShug0/audio.cpp)'s `audiocpp_server`; build it
for your GPU with its build script (on a Mac, see audio.cpp's README):

```bash
git clone https://github.com/0xShug0/audio.cpp ~/audio.cpp && cd ~/audio.cpp
scripts/build_linux.sh --backend vulkan --model-set custom --models ming3_tts \
  --deployment-build --target audiocpp_server
# --backend also takes cuda, or hip with --gpu-targets <your card> (audio.cpp calls HIP a test build)
```

Then turn it on in Settings, Add-ons, Read aloud, and tick the voice models. Restart AI Hub when the bar asks. In `config.yaml` it is:

```yaml
text_to_speech:
  enabled: true
  server_bin: /home/you/audio.cpp/build/linux-vulkan-release/bin/audiocpp_server   # for ming3-tts
  # backend: vulkan     # audio.cpp's backend; default follows gpu_backend (rocm: hip)
  models:
    - {model: ming3-tts, gpu_ids: [0]}       # instance "ming3-tts", port 9110
    - {model: lfm3-audio, gpu_ids: [0]}      # port 9111
    - model: qwen3-tts                       # port 9112
      gpu_ids: [0]
      voices:
        - {name: me, file: /home/you/voices/me.wav}   # WAV or MP3, 3–20 s of clear speech
```

Each entry takes `model` and optionally `name` (default: the model's name),
`gpu_ids` (one GPU, default `[0]`), `port` (default 9110 + its position),
`timeout` (per part, default 2m), `extra_args` (its own) and, for `qwen3-tts`
only, `voices`. A single model can also be set at the top of `text_to_speech`
(`model`, `gpu_ids`, `port`, `voices`, `extra_args`).

How it works:

- AI Hub turns the reply into plain speech: code blocks, images and links'
  URLs are left out, lists and headings become sentences, tables are read row
  by row. It splits the text into parts (a short first one, so playback starts
  after a sentence) and the browser plays each part while the next is spoken.
  Parts already spoken are kept in memory (up to 128 MB), so playing a reply
  again starts at once.
- The language is guessed from the reply (script, then common words for Latin
  languages) unless one is picked in Chat settings. A model asked for a
  language it doesn't speak says so instead of reading it badly.
- `lfm3-audio` and `qwen3-tts` run in llama-server with their own small
  context (4096), one slot and F16 KV cache; the global `extra_args` don't
  apply. llama-server downloads them with `-hf` on the first start.
- `ming3-tts`'s file is downloaded into the HuggingFace cache pinned to a
  commit and checked against its SHA-256, like the image models. AI Hub
  writes `audiocpp_server`'s config (into a private temp folder) and starts it
  on 127.0.0.1 with `--no-ui`, so it is reached only through AI Hub.
- The voice models show on the Instances page and can be stopped and started
  there, but not edited, deleted or picked as a chat model.
- If a llama-server voice model answers "this server does not support audio
  generation", it started without its audio part (the `mmproj` file next to
  the model): check its log, or name the file with `--mmproj-url` in its
  `extra_args`.
- Speed isn't measured yet; the estimate is 2–5 times faster than real time
  on a GPU. Read aloud is set in Settings, Add-ons; changing the audio.cpp
  program asks for the admin's password again, since AI Hub runs it.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
