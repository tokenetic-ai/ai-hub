# Users

AI Hub is made for one person who runs it (the **admin**) and the people they
share it with, such as a family, who just chat.

## The first start

On the first start the page asks for one thing only: **create the admin
account**. Until it exists the server answers nothing else (`/v1` gets 503
`not_set_up`, except its health check), so nobody else on your network can
become an admin, change anything or use the models. The page makes only that
one account: if two browsers try at once, one gets it and the other is told
to sign in. Your browser stays signed in, and from then on everyone signs in.

Then a few **setup steps** follow: the three models that fit this machine
best, best first (one tap downloads and starts the one you pick), accounts for your family with the address and QR
code to give them, and extras to turn on. Every step can be skipped, and
closing the page brings them back until you finish or skip them. **Settings →
About → Run the setup steps again** opens them later.

On a server without a browser, set the admin from the command line instead
(it works while AI Hub runs, and makes `NAME` an admin if there's no such
account):

```bash
sudo -u <service user> ai-hub -config /etc/ai-hub/config.yaml -set-password NAME
```

## Roles

- **Admin**: everything (models, instances, settings, API keys, dashboard,
  users).
- **User**: only the chat (and [Docs](docs.md#docs-chat-with-your-documents),
  unless `docs.users` is false). A user picks among the models that are
  running (and, with [load on request](loading.md#load-on-request), the
  sleeping ones, which their message loads), has their own chat history and
  chat settings, and uses what a chat uses (the image reader, image models,
  the prompt enhancer, read-aloud voices, documents). They can't start, stop
  or change anything and don't see GPUs or logs; with nothing running they
  are told to ask an admin. The server enforces this: a user's requests for
  anything but the chat are refused.

## Inviting your family

**Settings → Users** shows the address to give them and a QR code for it.
On a phone, they scan the code with the camera; on a computer, they open the
address. They must be on the same Wi-Fi (or network) as the machine AI Hub
runs on. Add an account for each person (name, password, role *User*) and
tell them their name and password. On a phone, *Add to Home Screen* (Safari)
or *Install app* (Chrome) makes AI Hub an app.

The address uses this machine's home-network IP; the `.local` name shown next
to it keeps working when the IP changes, on Apple devices and most computers.

## What family members see

Users get a simple chat: the model's name, the replies, and the chat
settings they understand (a system prompt for the chat, the read-aloud
voice). Model files, quantization, context size, speed, sampling numbers and
token statistics are for admins only.

Give each model a **name in the chat** (Instances → Edit → *Name in the
chat*), such as *Assistant* or *Fast helper*: that is what everyone sees. The
instance's own name stays its model id on `/v1` and in saved chats, and
changing only the chat name doesn't restart the model. In the config file it
is the instance's `label`.

**Settings → Chat → Model for new chats** picks the model new chats start
with, for everyone who hasn't picked another one (`chat.new_chat_model`).
When it isn't running, new chats get the first model that is. Models added in
the web UI start as *Always on*, so they are ready again after a restart.

## Managing accounts

Admins add accounts, change roles, set new passwords and remove accounts in
Settings → Users; removing an account deletes its chats, folders and projects.
An admin can't demote or remove themselves, so there is always one. Everyone
changes their own password from the account menu (top right), which signs
them out on their other devices; a password an admin sets signs that person
out everywhere. For a forgotten admin password, use `-set-password` on the
server as above.

Adding an admin, changing someone's role, setting someone else's password and
removing an admin ask for your password again, so someone who finds your
browser signed in can't make themselves an admin. Adding a user (the usual
way to invite someone) and the first admin on the setup page don't. Through
the API, send it as `admin_password` (the answer without it is 428).

Passwords are stored as PBKDF2-SHA256 hashes in `chats.db`; a session is an
HttpOnly cookie that lasts 30 days from the last visit. Ten wrong passwords
from one address within 5 minutes block it for the rest of that time;
passwords sent all at once count the same, so they get no more tries. At most
four passwords are checked at a time (each check is slow on purpose), so a
flood of sign-ins can't take every CPU: the rest wait their turn.

A database from an older AI Hub that has chats but no accounts shows the
setup page too; the admin made there takes over those chats, folders and
projects.

Accounts are for the page and the chat; `/v1` keeps its API keys, which only
admins add (Settings → OpenAI API).

---

AI Hub is made by [Tokenetic AI](https://tokenetic.ai). Using it in a
company? See [AI Hub Enterprise](../../README.md#ai-hub-enterprise).
