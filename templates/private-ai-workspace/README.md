# Private AI workspace

A team AI chat and a document assistant, with the conversations and files
kept in your own workspace.

## What it sets up

Two apps, each installed exactly as the app order page installs it, each
in its own space with its own login, data and backups. Nothing is shared
between them.

- **chat** (Open WebUI), named `<install name>-chat`: one chat window for
  AI models, with its history in its own PostgreSQL. It needs a model
  key: pick an OpenAI-compatible API key from your team's credentials at
  install. Hatchyard makes its admin before it gets its address.
- **docs** (AnythingLLM), named `<install name>-docs`: answers from the
  documents you upload, with its own volume. A model key is optional at
  install; you can also choose any provider in its settings later.
  Hatchyard turns on its sign-in with an admin before it gets its address.

The apps are installed one after the other, in that order.

## After install

1. Open each app's page from the install's progress page (or under Apps)
   and copy the admin login it shows once, to you.
2. **chat**: sign in at the address on its page; new chats start with the
   model set at install. Add people under the admin settings.
3. **docs**: sign in at the address on its page, choose your model under
   Settings > AI Providers unless you picked a key at install, make a
   workspace and upload a few documents.

Each app's own page in the marketplace says more, including that the chat
app runs as root inside its container because its image needs it.

## Removing it

Remove the install from its progress page: the apps are removed newest
first and their data is kept for a week, as for any app (or deleted at
once if you tick that box). If one app fails to install, the apps already
installed stay in place; the progress page says which one failed and why,
and Try again carries on from there.

## Tools

**What it offers your AI.** The gateway's apps tools: your AI can list the
apps, read each one's state, addresses and settings, and install one again
or remove it. The two apps offer no tools of their
own yet.

**Left out on purpose.** Reading chats and uploaded documents: they are
your team's private conversations and files, so no AI key reaches them
through the gateway.
