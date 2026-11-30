# Image generation

Make pictures right in the chat: describe what you want, or attach a photo
and say what to change.

AI Hub can run [stable-diffusion.cpp](https://github.com/leejet/stable-diffusion.cpp)'s
`sd-server` for one or more image models, each as its own instance on its own
GPU. Pick one in the chat and each message is a prompt: the reply is a picture,
saved in the chat. With a model that edits, attach an image (or press Edit on
one it made) and say what to change. "Make another" gives a new version with a
new seed. Other apps can use `POST /v1/images/generations` (OpenAI style) on
AI Hub's port, with `"model"` set to the image model's name.

Build `sd-server` for your GPU, with the same backend as `gpu_backend`, or
the GPU choice won't apply:

```bash
git clone --recursive https://github.com/leejet/stable-diffusion.cpp ~/stable-diffusion.cpp
cd ~/stable-diffusion.cpp
cmake -B build -DSD_METAL=ON       # a Mac
# cmake -B build -DSD_CUDA=ON      # NVIDIA (cuda)
# cmake -B build -DSD_VULKAN=ON    # Vulkan (vulkan)
# cmake -B build -DSD_HIPBLAS=ON -DGPU_TARGETS=<your card, e.g. gfx1100> \
#   -DCMAKE_C_COMPILER=clang -DCMAKE_CXX_COMPILER=clang++   # AMD with ROCm (rocm), ROCm's clang
cmake --build build --config Release -j   # sd-server lands in build/bin
```

Then turn it on in Settings, Add-ons, Image generation: the path of `sd-server` and the models to run, each on a GPU. Restart AI Hub when the bar asks. In `config.yaml` it is:

```yaml
image_generation:
  enabled: true
  server_bin: /home/you/stable-diffusion.cpp/build/bin/sd-server
  models:
    - {model: flux3-klein, gpu_ids: [0]}            # instance "flux3-klein", port 9096
    - {model: qwen-image-edit-2511, gpu_ids: [1]}   # instance "qwen-image-edit-2511", port 9097, on a second GPU
    # - {name: fast, model: z-image-turbo, gpu_ids: [0], port: 9300, timeout: 5m}
    # - {model: qwen-image-edit-2511-q8, gpu_ids: [0, 1]}   # two GPUs: the text encoder on the second
    # - model: z-image-turbo                    # with LoRAs: see LoRAs below
    #   gpu_ids: [0]
    #   lora_dir: /home/you/loras/z-image       # your own LoRA files
    #   loras: [z-pixel-art, z-realism]         # built-in LoRAs to download
```

Each entry takes `model` and optionally `name` (default: the model's name),
`gpu_ids` (default `[0]`), `port` (default 9096 + its position), `timeout` (per
image), `extra_args` (its own; the global ones don't apply), `lora_dir`,
`loras` and `load` (`always`, the default, or `on_demand`: see
[image models on request](loading.md#image-models-on-request)). The older single-model form still works: those keys at the top of
`image_generation`, run as the instance `image-gen`.

| `model` | Download | VRAM | Steps | Edits | License |
|---|---|---|---|---|---|
| `flux2-klein-4b` (single-model default) | 8.9 GB | about 10 GB | 4 | yes, up to 4 images | Apache-2.0 |
| `flux3-klein` | 10.8 GB | about 12 GB | 16 | yes, up to 10 images | FLUX Kommunity: commercial output only under US$5M revenue |
| `z-image-turbo` | 11.2 GB | about 12 GB | 8 | no: text to image only | Apache-2.0 |
| `qwen-image-2.1-turbo` | 18.2 GB | about 20 GB | 8 | yes, up to 4 images | Qwen Research License: non-commercial |
| `qwen-image-edit-2511` | 23.4 GB | about 24 GB | 4 (Lightning) | edits only, up to 3 images | Apache-2.0 |
| `qwen-image-edit-2511-q8` | 32.9 GB | about 26 GB + 9 GB on two GPUs | 4 (Lightning) | edits only, up to 3 images | Apache-2.0 |

**Licences.** Each model has its own licence, separate from AI Hub's. Most
presets (and the built-in LoRAs) are Apache-2.0, but two aren't free for every
business: `flux3-klein` allows commercial use of its pictures only under
US$5M revenue, and `qwen-image-2.1-turbo` is for non-commercial use only. The
column above is a summary; the model's card on Hugging Face is what counts,
so read it before using pictures in a business.

Files several models share (the FLUX.2 VAE, the Qwen3-4B text encoder) are
downloaded once. The files:

- `flux2-klein-4b`: FLUX.2 klein 4B Q8_0, Qwen3-4B Q8_0, FLUX.2 VAE.
- `flux3-klein`: FLUX.3 Image Klein Q8_0, Qwen3-VL-4B Q8_0, FLUX.2 VAE.
- `z-image-turbo`: Z-Image Turbo Q8_0, Qwen3-4B Q8_0, FLUX.1 VAE.
- `qwen-image-2.1-turbo`: unsloth's Qwen-Image 2.1 Turbo Q8_0, Qwen3-VL-8B Q8_0
  and its F16 vision weights, the Qwen-Image 2.1 VAE. It runs Turbo's fixed
  8-step schedule.
- `qwen-image-edit-2511`: Qwen-Image-Edit-2511 Q4_K_M (`-q8`: Q8_0),
  Qwen2.5-VL-7B Q8_0 and its F16 vision weights, the Qwen-Image VAE, and
  lightx2v's 4-step Lightning LoRA, applied to every image. It starts with
  `qwen_image_zero_cond_t=true`, without which 2511's edits degrade.

How it works:

- The first start downloads the files into the HuggingFace cache, each pinned
  to a commit and checked against its SHA-256, one model after another. A file
  already fetched from the Models page (same name and size under `main`) is used
  as is. Meanwhile the model shows as downloading, with progress in its log, and
  it starts by itself when its files are in.
- `sd-server` always listens on 127.0.0.1: it has no auth and answers any
  browser origin, so the chat and other apps reach it only through
  AI Hub. A model shows as running only once all its weights are in memory,
  so the first picture doesn't wait for the disk. Older `sd-server` builds
  load the weights at start (`--eager-load`). Builds from 2026-11-24 on load
  them for the first picture, so AI Hub has the model make one tiny picture
  while it shows as starting. If that picture fails (out of memory, say),
  the start fails with the reason.
- With two GPUs in `gpu_ids`, the model runs on the first and its text encoder
  on the second (`--backend all=rocm0,te=rocm1`, or `vulkan0`/`cuda0`).
- The chat sends the size picked in the composer (1024 × 1024 by default) and
  the chat's seed setting; with no seed, every image gets a random one, shown
  under it. An edit keeps the shape of the attached image, at about the picked
  size's number of pixels. While an image forms, the reply shows the step and a
  rough preview; Stop cancels the job in `sd-server`.
- A model that can't edit refuses an attached image instead of ignoring it, and
  an edit-only model refuses a message without one; the composer warns first.
- A chat model asked about the image later sees the note "[An image was
  generated for this request.]", not the picture.
- `/v1/images/generations` uses each model's own defaults (steps, CFG,
  schedule) and LoRA (Lightning for the Qwen edit models).
- On an older 32 GB AMD GPU expect roughly 20–40 s per 1024 × 1024 image with
  the 4B models and minutes with the 20B Qwen edit model (estimates); newer
  GPUs are faster. The presets use Q8_0, Q4_K_M or F16 files where it
  matters: older GPUs have no BF16 or FP8 math.
- Image generation is set in Settings, Add-ons: the `sd-server` program
  (changing it asks for the admin's password again) and the models, each on a
  GPU. The Instances page can't edit or delete the image models themselves.

## LoRAs

A LoRA adds a style or a skill to an image model. In the chat, open Chat
settings (or press the LoRA button next to the image size) to pick up to four
for the image model, each with a strength from 0 to 2. The choice is saved with
the chat, for each image model. The LoRAs used and their strengths are shown
under each image. Many LoRAs are trained on trigger words: the picker shows
them, and "Add to message" puts them in the prompt.

Built-in LoRAs are pinned like the models (commit and SHA-256) and downloaded
with the model's files when you list them under `loras`. All are Apache-2.0:

| `loras` name | For `model` | What it does | Prompt with |
|---|---|---|---|
| `z-pixel-art` | `z-image-turbo` | Retro pixel art (162 MB) | `Pixel art style.` |
| `z-realism` | `z-image-turbo` | More photographic skin, light and detail (81 MB) | `Realism` |
| `z-classic-painting` | `z-image-turbo` | Old-master oil painting (162 MB) | `class1cpa1nt` |
| `klein-pixel-art` | `flux2-klein-4b` | Game sprites; strength 0.85 to 1.4 (310 MB) | `pixel art sprite, game asset, transparent background` |
| `klein-anime` | `flux2-klein-4b` | Anime illustration (176 MB) | `anime_style` |
| `klein-sketch-to-image` | `flux2-klein-4b` | Attach a sketch, describe the finished picture (88 MB) | |
| `qie-multiple-angles` | `qwen-image-edit-2511`, `-q8` | The attached picture from another camera position (281 MB) | `<sks> front view eye-level shot medium shot` |
| `qie-anything2real` | `qwen-image-edit-2511`, `-q8` | Drawings, anime and paintings to photos (585 MB) | `change the picture 1 to realistic photograph, ...` |
| `qie-object-remover` | `qwen-image-edit-2511`, `-q8` | Removes what you name, keeps the background (225 MB) | `Remove the ...` |

Your own LoRAs go in the model's `lora_dir`, a folder on the server:
`.safetensors` (or `.gguf`) files, in subfolders up to two levels deep. They
show up in the picker within a few seconds, without a restart. A LoRA only
works with the model family it was trained for (a Z-Image LoRA on Z-Image
Turbo, a FLUX.2 klein 4B LoRA on `flux2-klein-4b`), so give each model its own
folder. sd.cpp reads LoRA, LoHa and LoKr files in the kohya, diffusers and
ComfyUI layouts.

How it works:

- sd-server reads LoRAs from one folder per model (`--lora-model-dir`) and
  takes only real files inside it. So built-in LoRAs are linked into the
  folder's `ai-hub/<model>/` subfolder: hard links to the HuggingFace
  cache's copies (no extra disk), or copies when the folder is on another disk.
  AI Hub removes files from that subfolder when they leave `loras`;
  leave it to AI Hub. A model without `lora_dir` keeps its built-in
  LoRAs in `ai-hub-loras/<model>/` next to the HuggingFace cache.
- Every LoRA a chat or `/v1/images/generations` asks for must be one the model
  lists; anything else is refused. Over `/v1`, add
  `"lora": [{"path": "z-pixel-art", "multiplier": 0.8}]` (a built-in name, or
  a file's path in `lora_dir`).
- The models are quantized, so sd.cpp applies LoRAs while sampling instead of
  merging them into the weights: each step is somewhat slower and uses more
  VRAM, but LoRAs change from one image to the next without reloading.

## Prompt enhancer

Image models draw much better from a detailed description than from a few
words. With the prompt enhancer on, an **Enhance** button sits next to the
image size whenever an image model is picked in the chat. Write a short prompt
("a lake"), press Enhance, and a detailed description replaces it in the
message box: medium and style, scene, lighting and camera, each subject's
colours, materials and place in the frame, any text to render in quotes. Read
it, change what you like, then send. **Undo** (or Ctrl/Cmd+Z) puts your own
words back. Pressing Enhance while it works cancels.

It uses the [image reader](chat.md#image-reader)'s model, which is already loaded, so
it needs **no extra VRAM**. Turn on the image reader and the prompt enhancer
in Settings, Add-ons, and restart AI Hub when the bar asks. In `config.yaml`
it is:

```yaml
prompt_enhancer:
  enabled: true
  # timeout: 2m            # per prompt
```

How it works:

- The prompt goes to the model with Black Forest Labs' instructions for
  prompt upsampling (`pup_system_prompts.json`, their file for FLUX.3 klein,
  unchanged; written for any capable LLM), thinking off and greedy decoding.
  For a new image the picked size's shape goes along (`TARGET CANVAS: 7:4` for
  1344 × 768), so the description is composed for it. The answer is English
  whatever language the prompt was in, and at most 1024 tokens.
- With images attached and a model that edits, the images go along (the image
  reader sees them) and the answer is an edit instruction written around what
  is in them ("Change the dog in the first image so that it wears..."). A
  model that can't edit gets a description for a new image; the images stay
  out.
- The description is plain English prose, so it suits every image model
  (FLUX.2 and FLUX.3 klein, Z-Image, Qwen-Image), not a list of tags.
- The image reader's model (the stock `qwen3.5-4b` by default) refuses some
  prompts, as most chat models do. With `qwen3.5-2b` as the reader it is
  faster and 1.5 GB smaller, but writes simpler descriptions. The
  `qwen3.5-4b-heretic` preset has its refusals removed and enhances any
  prompt; it isn't for a family's machine, so pick it only knowing that.
- Each press is counted on the Dashboard as "Prompt enhancing" under the image
  reader. The image reader's row on the Instances page shows the "Prompt
  enhancer" tag.
- Another model can do it instead, in an instance of its own,
  `prompt-enhancer` (port 9120), with the same keys as `image_recognition`
  (`model` as `owner/repo:QUANT` or a `.gguf`, `gpu_ids`, `port`,
  `context_length` (8192 by default), `extra_args`). That model needs VRAM of
  its own: size it against what the card has free.
- The prompt enhancer is set in Settings, Add-ons, and applies after Restart
  AI Hub.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
