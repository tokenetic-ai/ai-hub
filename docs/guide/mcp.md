# MCP servers

An advanced feature, for those who like to tinker: most homes don't need it.

[MCP](https://modelcontextprotocol.io) servers give models tools: files,
GitHub, databases, other services. AI Hub connects to the servers set in
Settings → MCP servers (or listed in `config.yaml`) and shows each one there: its
state, protocol version, tools and log, with a Start/Restart button. Chats
pick servers in the composer's Tools menu, and each call asks first unless
the server says otherwise (see [MCP tools in the chat](#mcp-tools-in-the-chat)).

```yaml
mcp:
  servers:
    fs:                                # id: a-z 0-9 _ -, at most 32 characters
      command: /usr/bin/npx            # a program run over stdio: an absolute path
      args: ["-y", "@modelcontextprotocol/server-filesystem@2026.8.31", "/srv/share"]
      env: {npm_config_cache: /var/cache/ai-hub/npm, TOKEN: "${FS_TOKEN}"}
      cwd: /srv                        # optional
      timeout: 60s                     # per tool call (default 60s)
      tools: [read_file, search_files] # optional: only these
      preload: true                    # start with AI Hub, not on first use
      approve: readonly                # ask (default), readonly or auto: see below
      users: true                      # accounts with the user role may use it
    github:                            # a Streamable HTTP endpoint
      url: https://api.githubcopilot.com/mcp/
      headers: {Authorization: "Bearer ${GITHUB_PAT}"}
      # instructions: true             # pass the server's own instructions to models
```

- **stdio or HTTP.** `command` (with `args`, `env`, `cwd`) runs a program;
  `url` (with `headers`) talks to a Streamable HTTP endpoint. The old
  HTTP+SSE transport (URLs ending in `/sse`) is refused with an error that
  says so; servers that have it usually have `/mcp` too.
- **Pasting.** The `"mcpServers"` object from a server's README (Claude
  Desktop, Cursor) can go under `mcp:` as is, next to or instead of
  `servers:`; `type: http` or `stdio` is accepted, `sse` refused. Unknown keys
  are an error.
- **Protocol versions.** Both the current revision (2026-07-28, stateless)
  and the older ones most servers still speak (2025-11-25 back to 2024-11-05,
  with `initialize`) work: AI Hub asks `server/discover` first and
  falls back to `initialize`, and remembers which one a server speaks.
- **Starting.** A server starts when it is first used (or at boot with
  `preload: true`, or with Start in Settings). A program that exits is started
  again after 2 s, then 4 s, … up to a minute; one that ran for over a minute
  starts at 2 s again. A program is stopped by closing its input, then
  SIGTERM, then SIGKILL, five seconds apart, and anything it started goes with
  it (its own process group).
- **Secrets: `${VAR}`.** `${NAME}` in `args`, `env`, `url` and `headers` is
  filled in from Settings, System, Secrets, else AI Hub's own environment,
  when the server starts; a missing one shows "Missing env NAME" instead of
  starting it. Put secrets in `env` for a program and in `headers` for an
  address where you can: a program's arguments show in the machine's process
  list, and an address can end up in logs. Changing an MCP server asks for
  the admin's password, so a borrowed session can't send a secret elsewhere.
  Under systemd, an environment file works too (`sudo systemctl edit ai-hub`):

  ```ini
  [Service]
  EnvironmentFile=/etc/ai-hub/secrets.env
  # or, simpler: set each NAME in Settings, System, Secrets (Advanced)
  ```

  with `GITHUB_PAT=...` lines in `/etc/ai-hub/secrets.env`
  (`chmod 600`, owned by the service user), then restart the service.
- **npx and uvx.** `command` must be an absolute path (`which npx`). The
  program gets only `HOME`, `LOGNAME`, `PATH`, `SHELL`, `TERM` and `USER` from
  AI Hub, plus its own `env`; under systemd `PATH` is the system's
  (`/usr/local/bin:/usr/bin:/bin`…), so a Node from nvm isn't found by npx's
  `#!/usr/bin/env node`. Install Node (or uv) system-wide, or set `PATH` in the
  server's `env`. npx downloads the package on first start (it has 60 s);
  pin the version (`@…@2026.8.31`) so an update can't change what runs
  without you noticing, and point `npm_config_cache` at a folder the service
  user can write.
- **Sign-in.** OAuth isn't supported: give a token in `headers`
  (GitHub's and Hugging Face's MCP servers take a personal access token as
  `Authorization: Bearer`). A server that asks for OAuth shows "Needs a
  token"; the discovery URLs it names are never fetched.
- **Tools.** Each tool is offered to models as `<server>_<tool>` (letters,
  digits, `_` and `-`, at most 64 characters); a name that two tools would
  share is left out, and so is a tool whose definition breaks the spec's
  header rules. Settings lists what was left out and why.

**Security.** An MCP server runs with AI Hub's rights: whatever the
service user can read or reach, so can it. That is why adding or changing
a server (in Settings, MCP servers, or by importing a config) asks for the
admin's password again and its program must be an executable file on the
machine, a program gets a
minimal environment instead of AI Hub's, and HTTP servers are reached
without proxies and without redirects to another host. What tools return,
and their descriptions and "read-only" hints, are the server's words, not
checked facts: add only servers you trust, and prefer `tools:` to limit them.

## MCP tools in the chat

With MCP servers configured, the composer's switches become one **Tools**
button (for models that can call tools; a model that can't shows "No tools"
and says why). Its menu has a box for each built-in tool (Web search, Read
pages) and each MCP server, and ▸ next to a server lists its tools to pick
only some. The number on the button is how many tools the chat sends.

- **Per chat.** The choice is the chat's own (`params.tools.mcp`: a server
  on, off, or a list of its tools). Chats that don't choose follow Settings →
  Chat → "MCP servers in new chats" (`chat.mcp_servers` in `config.yaml`).
- **At most 32 tools** go to the model in one request; the built-ins first,
  then the servers in id order, the rest left out. Small models pick worse
  from long lists, so the menu warns past 32: pick the tools you need.
- **Approvals.** `approve: ask` (the default) shows a card before every call:
  the server, the tool and its description, the arguments, whether the server
  says it only reads or may change things, and for admins the server's
  command line or address. Allow once, allow this tool or the whole server
  for the rest of the chat, or deny (with a reason the model reads).
  `approve: readonly` runs tools that say they only read (`readOnlyHint`)
  without asking and asks for the rest; `approve: auto` never asks. The
  server's hints are believed only because you configured the server.
- **Approvals expire with the config.** An "in this chat" approval is tied to
  the server's entry in `config.yaml` (a hash of it): change the entry and
  every chat asks again.
- **Changed tools are held back.** The first time AI Hub sees a tool it
  pins its definition (name, description, schemas, hints) in `chats.db`. If a
  server later changes it, the tool is no longer offered to models, earlier
  approvals of it stop counting, the dashboard's activity feed says so, and
  Settings → MCP servers shows the change as a diff with **Accept the
  change**. New tools on a server appear as "new" for a week; limit a server
  with `tools:` to keep new ones out.
- **What the model gets.** Results are wrapped as
  `<tool_result server="…" tool="…" untrusted="true">…</tool_result>`, and
  the system prompt says that tool results are data, not instructions.
  Pictures a tool returns are kept with the reply and shown in the call's
  card; a model that sees images gets them, others get the image reader's
  description (when it is on) or a note. A server's own `instructions` reach
  the model only with `instructions: true`.
- **Accounts.** A user sees only servers with `users: true`, never their
  command lines or errors; admins see all.
- **Settings and the dashboard.** Settings → MCP servers counts each server's
  calls, failures, denials and average time since the start. Failed and
  denied calls go to the activity feed with the server and tool, never the
  arguments.

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
