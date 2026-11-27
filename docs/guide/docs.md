# Docs: chat with your documents

**Docs** in the menu holds projects: a name, optional instructions, documents
(its *sources*) and chats. Make a project, drop in the documents you work with,
then ask about them in the project's chats. The answers come from those
documents and cite them: each `[n]` in a reply is a chip, and a click opens the
source with the cited passage highlighted (and its page, for a PDF). Under the
reply, a row lists what it was given, numbered, with the cited ones marked.

Turn it on in **Settings → Add-ons → Documents (Docs projects)** and restart
AI Hub when the bar asks. In `config.yaml` it is:

```yaml
docs:
  enabled: true
  max_project_mb: 2048   # originals in one project (default)
  max_user_mb: 10240     # originals in all of an account's projects (default)
  users: true            # accounts with the user role may have projects (default)
  # Search by meaning (optional; see "Search models" below):
  # embedder: qwen3-embedding-0.6b
  # reranker: qwen3-reranker-0.6b
```

- **A project** opens on the chat page: its panel replaces the chat history,
  with the project's chats above its sources. On a phone the panel is the
  **Sources** tab. Its menu (⋯ → **Project settings**) sets the name, the
  **instructions**, which go into every chat of the project after the general
  system prompt, and the two switches below. Deleting a
  project deletes its sources; its chats are kept in the chat list or deleted
  with it, as you choose. The chat history lists projects with chats under
  **Docs**.
- **Sources**: drop files on the panel or choose them, up to 32 MB each and at
  most 2,000 per project. Text files, Markdown, HTML, CSV and code are read by
  AI Hub. PDFs (page by page) and Office files are read by
  [Tika](chat.md#setting-up-tika) when it's set up, else by the browser while you
  add them (if Tika is down, the browser reads them instead). A PDF without a
  text layer is marked as scanned: its pages aren't read yet. Only the checked
  sources are used in answers; **All** checks or unchecks them all. Click a
  source to see the text the model reads, page by page, and download the
  original. Once read, a source is indexed for search in the background
  ("Indexing for search" on its row, usually a moment).
- **Small projects, whole documents**: when the checked sources fit in half of
  the model's context (counted with its own tokenizer), they go whole into the
  chat's system prompt, in the order they were added, so a model can quote
  and compare them exactly. The block stays the same while the sources do, so
  llama-server's prompt cache keeps it from one message to the next.
- **Bigger projects, passages**: when they don't fit, the project panel says
  so, and each message is searched for instead: the passages of the checked
  sources that match it best (keyword search with English stemming, BM25;
  with the [search models](#search-models) also by meaning, and reranked;
  each widened with the passages around it and put back in document order)
  go with that message, up to a quarter of the context (at most about 6,000
  tokens). The passages are stored with the message and
  sent unchanged on every later turn, so the prompt cache holds and a reload
  shows the same sources; regenerating a reply reuses them, editing the
  message searches again. While it searches, the reply shows an animated
  step with where the search is ("Reading the question…" for a follow-up,
  "Searching the sources…", "Ranking 40 passages…" with a bar over the time
  that should take, then "Found 8 passages in 3 sources"). The row under the
  reply says how they were found ("keyword and meaning search, reranked", or
  why a stage was skipped), what it searched for and how long the search
  took. A `search_docs` call's card says the same while it ranks.
  **Long chats**: when a conversation's passages would no longer fit the
  model's context, the oldest messages' passages are left out (oldest
  first, in one step down to about 60% of the room, so the prompt cache
  holds between those steps); each such message keeps a one-line note of
  which passages from which sources it had, and its reply's citations still
  open them. The latest earlier passages stay as long as anything else can
  go. The reply's row says how many earlier messages' passages were left out.
  If a chat (in a project or not) still outgrows the model, the reply says
  "The conversation no longer fits this model's context" instead of an error
  from llama-server.
- **Follow-up questions**: from the second message of a project chat on, the
  chat's own model first turns the message into a search that makes sense on
  its own: "What's its warranty?" after a question about the X200 dishwasher
  is searched as "X200 dishwasher warranty", and a message that asks about
  two things gets two searches whose results are ranked together. A thanks
  or a greeting gets no search at all: the reply keeps the passages of the
  earlier message, with their numbers. It is one short request (thinking
  off, a few dozen tokens) sent as a continuation of the chat's own prompt,
  so the model's prompt cache serves the conversation and the reply after it
  still finds it cached, on a one-slot model too. If the model doesn't
  answer within 5 seconds, or answers something unusable, the message is
  searched as written and the reply's row says so. A long message (over
  about 400 tokens) is searched as written. The dashboard shows these
  requests as "Search queries".
- **How many passages, and when none fits**: with a reranker, a message gets
  fewer passages when the reranker's scores fall off sharply after the third
  or drop under its floor (the row says "the best 4 kept"), never fewer than
  three and never more than eight. When even the best passage scores under
  the floor, the reply's row says **No close match found**: the three
  closest go to the model marked as weak matches, with a note to search
  again with other words (when the Docs tools are on) or say that the
  sources don't cover it (strictly so with "Answer only from the sources"
  on). Without a reranker every search keeps its best eight, as before.
- **Docs tools**: in a project chat the composer has a **Docs** switch, on by
  default, for models that can call tools: `search_docs` (search again, with
  other words or in one source), `read_document` (read a source in order, from
  a page or where the last call stopped) and `list_documents`. They read only
  this project's checked sources. What they return is numbered after the
  passages, and web results after that, so every `[n]` in a reply means one
  thing.
- **Summaries and suggested questions**: once a source is read, a chat model
  writes a short summary of it and three questions it answers, from its
  headings and its beginning. The summary shows under the source (the arrow
  on its row, or hover the name) and at the top of the source viewer; the
  questions are chips in an empty project chat and in the viewer, and a
  click puts one in the message box. This happens in the background and
  only on a chat model that is already loaded and idle: a summary never loads
  or unloads a model, never keeps one loaded past its idle time, and stops
  the moment a message or another load wants that model (it is tried again
  later). With no model up the sources wait. They show on the dashboard as
  "Source summaries".
  **Summaries help search too**: a source's summary is read with each of its
  passages by keyword search, the embedder and the reranker (not by the chat
  model, which gets the passages as they are), so a passage that never names
  its subject (a city guide whose pages say "the city", a file called
  `scan_0017.pdf`) is still found when you ask by name. In a benchmark with
  the default search models, on such sources the right passage came first
  in 91% of questions instead of 67%; on the other sets it changed nothing. When a summary is written, the source is
  indexed again in the background: its keyword rows at once, its vectors
  remade while search goes on with the old ones, which are swapped for the
  new ones when the whole source is done. A project's settings (⋯ →
  **Project settings**) turn summaries off: then none are written or shown,
  and search reads only the passages, their source's name and headings (the
  sources are indexed again without them).
- **Describe each passage for search** (project settings, off by default):
  a model that is already loaded and idle writes a sentence for each passage
  that places it in its document ("the 2000 census section of Sharp County,
  Arkansas"), and keyword search, the embedder and the reranker read it with
  the passage (the reranker reads it in place of the summary; the chat model
  never gets it). It helps long documents with many similar sections (in a
  benchmark on long articles the right passage came first in 84% of
  questions instead of 76%) and does nothing for papers, so check with
  **Evaluate search**. It is slow: about an hour of an idle model per
  hundred documents (estimate), done in the background after the summaries.
  The image reader's model writes them while it runs (a 4B; a 9B wrote no
  better), else an idle chat model; like summaries it never loads a model
  and stops the moment someone needs that model (an image description
  included). A source is searched with its descriptions only once every
  passage has one (an answer that is empty, cut off or a copy of the passage
  counts as none, and that passage keeps the summary), indexed again the same
  way as for a summary. The project panel shows "Describing passages for
  search: 340 of 2,100 · written by image-reader"; the dashboard shows the
  requests as "Passage descriptions". Turned off, search goes back to the
  summaries and the descriptions are kept: turning it on again costs no model
  time. They survive a rebuild of the search index (they are in `chats.db`).
- **Answer only from the sources** (project settings, off by default): off,
  answers lean on the sources and say when they don't contain the answer,
  then may add what the model knows; on, the model says the sources don't
  cover it and stops there. It changes only the instructions the model gets
  about the sources, which stay the same from one message to the next.
- **Private**: a project, its sources and its chats are only their owner's;
  anyone else gets "not found". Text inside a source is treated as data: the
  model is told never to follow instructions found in it (the same goes for
  the summaries' input).

The originals and their text are files in a `project-files/` folder next to
`chats.db` (named by their SHA-256, never by the uploaded name); the projects'
list is in `chats.db`. Back up both together. The search index is `rag.db`
next to them: it is made from the stored text (and the vectors from it), so it
needs no backup. Delete it and it is rebuilt at the next start; admins can
also rebuild it from the bottom of the Docs page (**Rebuild index**, with its
size, its queue and the search models' state).

## Search models

Keyword search finds names, numbers and the words you use; it misses a
question asked in other words ("buy an automobile" against "purchase a car").
Two optional models fix that, both small llama-servers that AI Hub
downloads, pins (commit and SHA-256, like the image models) and runs on one
GPU, the first unless you pick another:

```yaml
docs:
  enabled: true
  embedder: qwen3-embedding-0.6b   # "" (the default): keyword search only
  reranker: qwen3-reranker-0.6b    # "" (the default): off
  gpu: 0                           # the first GPU (default); another if this one is busy
  # rerank_top: 40                 # candidates the reranker reads, 10-100 (default)
  # rerank_seconds: 10             # how long it may take in a chat's search, 2-30 (default)
  # embedder_port: 9130            # defaults; both listen on 127.0.0.1 only
  # reranker_port: 9131
  # embedder_args: [-fa, "off"]    # after the preset's flags, replacing those it sets again; the global extra_args don't apply
  # reranker_args: []
```

| Preset | Role | File | VRAM | Notes |
|---|---|---|---|---|
| `qwen3-embedding-0.6b` | embedder | `Qwen/Qwen3-Embedding-0.6B-GGUF` Q8_0, 639 MB | ~1.6 GB | the default pick; 1024 numbers per passage; ~18 passages/s |
| `qwen3-embedding-4b` | embedder | `Qwen/Qwen3-Embedding-4B-GGUF` Q4_K_M, 2.5 GB | ~4 GB | about 4.6 times slower; after reranking no better than the 0.6B in the benchmark; only if the GPU has the room |
| `harrier-0.6b` | embedder | `mradermacher/harrier-oss-v1-0.6b-GGUF` Q8_0, 639 MB | ~1.6 GB | Microsoft's harrier, a community conversion: for comparing |
| `qwen3-reranker-0.6b` | reranker | `ggml-org/Qwen3-Reranker-0.6B-Q8_0-GGUF`, 639 MB | ~1.6 GB | the default pick; 40 candidates in ~2.6 s |
| `gte-reranker-modernbert-base` | reranker | `jolleyboy/gte-reranker-modernbert-base-GGUF` Q8_0, 161 MB | ~0.6 GB | the fast one: 40 candidates in ~0.7 s, keeps about two thirds of the Qwen reranker's gain; English |

The VRAM and speeds were measured on an older 32 GB AMD GPU, otherwise idle
(what each process held after work, at the presets' flags; harrier is the
same model size as the Qwen 0.6B and wasn't run); a newer GPU is faster.
Check that GPU's free VRAM (the Instances page, or `rocm-smi` / `nvidia-smi`)
before turning both on, especially next to image models. Once they
run, the Instances page shows each one's real VRAM. Turning Docs on never
downloads a model by itself: only an `embedder` or `reranker` line does. The `bge-reranker-v2-m3` preset was removed (it ranked worse than gte
and was slower); a config that still names it doesn't start and says which
to use instead.

- **The embedder** (`doc-embedder`) turns every passage into a vector, in the
  background after it is indexed (the Docs page's admin line shows how many
  are done). A message's search then also compares the question with every
  passage of the project by meaning, and the two lists are fused (RRF). Until
  all of a project's checked sources have their vectors, its search stays
  keyword only. Changing `embedder` embeds every passage again, in the
  background; vectors of two models are never mixed. A source whose
  passages read differently (its summary was written or turned off, it was
  renamed) keeps its vectors in search while new ones are made, then swaps
  them all at once; the admin line says how many are being made again.
- **The reranker** (`doc-reranker`) reads the question with each of the best
  40 candidates (`rerank_top`) and orders them; it is where most of the
  quality comes from. In a chat it gets 10 seconds (`rerank_seconds`; an idle
  older 32 GB AMD GPU needs about 2.6 s for 40 with the Qwen reranker). It
  sends only as many of the candidates as it should get through in that
  time, going first by a figure for its preset and then by how fast it really
  was; the rest keep their fused order after them, and the reply's row says
  "only the first N of 40". When even a few wouldn't fit, or it isn't ready,
  the fused order stands and the reply says so. One slow search (the GPU
  busy with an image, say) never lowers its rate below what the last
  finished request measured, and a rate too slow to rerank anything is tried
  again after five minutes.
- **Slots**: the embedder and the Qwen reranker run two slots of 2,048
  tokens (`-np 2 -c 4096`). On an older AMD GPU four or eight indexed no
  faster (the card is busy with two) and cost 448 MiB more per two; on a Mac
  more slots did help. Flags in `embedder_args`/`reranker_args` replace the preset's
  and AI Hub's own (`-c`, `-np`, `-ngl`, `-ctk`…: each goes once on
  the command line), and a setting whose slots are too small for the
  longest passage is refused at start.
- Both degrade instead of failing: no embedder (or it is loading, or it
  crashed) means keyword search; no reranker means the fused order.
- They are service models like the image reader: started with AI Hub,
  never unloaded, not editable on the Instances page, and only AI Hub
  talks to them (they listen on `127.0.0.1`).

## Evaluating search

How well does the search find the right passages in *your* documents, and
does a model or setting change make it better? Admins can measure it on a
project: ⋯ → **Evaluate search**, pick a questions file, **Run**. Each
question is searched with the project's live index and search models, five
ways (keywords only, meaning only, both fused with RRF, reranked, and
reranked as in a chat; two more without the added context, the sources'
summaries and the passages' descriptions, when the index holds any), and the drawer shows a table, the misses and the score
distributions; **Result as JSON** downloads all of it. Only the project's
checked, read and indexed sources are searched, as in a chat; the last
result is kept until AI Hub restarts. A chat model is used only for
follow-up questions (below), and only one that is already running.

The questions file is JSON. Each question names the source that answers it
and, best, a short quote of the passage (copy a few words from the source
viewer; case and spacing don't matter):

```json
{
  "name": "Tides, first set",
  "questions": [
    { "question": "How often does the tidal current turn?",
      "source": "tides.pdf", "quote": "turns twice a day" },
    { "question": "Which knot makes a fixed loop?",
      "expect": [{ "source": "knots.md", "quote": "the bowline" },
                 { "source": "sailing-handbook.pdf" }] },
    { "question": "And how do I untie it?",
      "after": [{ "role": "user", "content": "Which knot makes a fixed loop?" },
                { "role": "assistant", "content": "The bowline makes one." }],
      "source": "knots.md", "quote": "push the bight" },
    { "question": "What does it say about solar panels?" }
  ]
}
```

- `source` is a source's name, without its extension if you like, or a part
  of the name only one source has; `quote` is matched inside that source's
  text. Without a quote any passage of the source counts.
- `expect` lists several places; finding any of them is a hit.
- A question with neither has no answer in the sources: it isn't scored, but
  its best scores are reported (see the floor below).
- `after` makes a follow-up question: the conversation before it, user first,
  assistant last, alternating. Follow-ups get two more rows: **Follow-ups,
  the message as is** (the fullest search of the question as written) and
  **Follow-ups, query plan** (a chat model rewrites it first, as a chat does
  from its second message, then the same search). The plan row's note counts
  the rewrites, the questions it said need no search (a miss for one with an
  answer) and the failures (searched as written, as in a chat), and each
  question shows what was searched for. The model is the file's top-level
  `model` (an instance's name), or else a running chat model, the project's
  chats' first; one that isn't running is never loaded for this, and the
  rows say "no chat model is running". The eval gives each plan up to 30
  seconds (its conversations aren't in the model's prompt cache as a chat's
  are) and says how many took longer than a chat waits.
- Optional: `id`, `note`, and top-level `budget` (tokens of passages, 6,000
  by default, the most a chat gives) and `model`. A bare list of questions
  works too. At most 500 questions; unknown keys are refused.

What the table says, per search: **Hit@k** is the share of questions with
an expected passage among the first k (1, 3, 8) of the 100 candidates,
**Source@k** the same counting any passage of an expected source (another
part of a short source often answers too), **Recall@8** the share of
expected places among the first 8, **MRR** the mean of 1/rank of the first
expected passage, **In passages** the share of expected places in what the
model would get (the best passages widened with their neighbours, within the
budget), and **Time** the median search time. The misses list the questions
that went wrong somewhere, with each search's rank and what was found first.
In the row **Reranked** the reranker gets a minute per question, so it reads
every candidate; **Reranked (as in a chat)** gives it the chat's
`rerank_seconds` and its rate, so it reads what a chat's would (every
candidate, only the first ones, or none), and its note says which. The result
also says how many questions took longer than a chat allows. The eval's
searches teach the reranker its rate too, as chats' do. When the index holds
added context (the sources' summaries, the passages' own descriptions), two
more rows run without it: **Keyword, without added context** and
**Reranked, without added context** (keyword search and the reranker
without either), to show what it adds. Meaning search can't leave it out per
question, so those rows use the vectors the index holds, and the setup line
says how many passages' vectors were made with it and how many passages have
their own description. With passage descriptions on and at least 10
questions answered, a note suggests turning them off when the reranked row
with the added context (the keyword row without a reranker) ranked no better
than the one without.

About 30 questions is enough to see differences: some with exact names and
numbers, some asked in other words than the document uses, some with the
answer spread over two places, and a few the sources don't answer. To
compare models, run the same file before and after changing `docs.embedder`
or `docs.reranker` in Settings, Add-ons, Documents (restart, and wait until the Docs page says
every passage is embedded again); the result records the presets, the
chunker and the timings.

**The reranker's floor and gap**: each reranker preset has a floor (Qwen
0.002, gte 0.1; scores are 0 to 1 for every reranker, gte's raw scores go
through a sigmoid) and a gap (Qwen 0.5, gte 0.3): after reranking, a list is
cut where the scores drop by the gap or more past the third passage and
where they fall under the floor, and a search whose best passage is under
the floor has no close match. They are set low on purpose. Each reranked
row's **Depth** line says what that did: how many passages it kept on
average, how many lists it cut, for how many questions it cut an expected
passage away, and how many questions with and without an answer got "no
close match". Under **Scores** the eval lists the meaning search's cosine
scores and the reranker's scores for the expected passages and for the
others, and the best score of each question without an answer, with what a
floor at each level would keep and drop: the data for setting the presets'
floors.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
