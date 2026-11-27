# Security policy

## Reporting a problem

Please **don't open a public issue** for a security problem. Email
[support@tokenetic.ai](mailto:support@tokenetic.ai) instead, with:

- what the problem is, and what someone could do with it;
- how to reproduce it: the request, the setting or the steps;
- the AI Hub version (Settings → About, or `ai-hub -version`) and your
  operating system.

We'll confirm we got your report, keep you posted while we work on it, and
credit you when the fix is out if you'd like. Please give us time to release
a fix before you publish anything.

## Versions

Fixes go into the newest release. If you can, check that the problem is
still there in it before reporting.

## What's in scope

AI Hub itself: the web page and its API (`/api`, `/v1`, MCP), accounts,
passwords and sessions, the settings and the password checks on risky ones,
how it starts and exposes the model servers, the web tools (`fetch_url`,
web search), and `install.sh`.

Some things are as designed, and documented in the README's
[Security in short](README.md#security-in-short):

- AI Hub is made for a **trusted network**. It serves plain HTTP there; only
  `/v1` can be reached from the internet, through Tailscale Funnel, which
  adds HTTPS.
- With no `/v1` API keys set, `/v1` accepts requests from your network.
- An **admin** is trusted: with their password they can change any setting,
  including which programs start the models.
- What a model writes is its own: wrong or unwelcome answers aren't security
  problems (an answer that runs code in the page or reaches another account
  is).

Problems in `llama-server`, `sd-server`, the voice server, Apache Tika or
SearXNG themselves belong to those projects; how AI Hub starts, reaches or
exposes them is in scope.
