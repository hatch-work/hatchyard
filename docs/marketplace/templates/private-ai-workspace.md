# Private AI workspace

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A team AI chat with its history kept in your own workspace, and a document assistant that answers from your own files, each as its own app with its own login.

**Use this when** your team wants AI chat and answers from its own documents, with the conversations and files kept in your own workspace.

- Kind: Template
- Publisher: [Hatch Work](https://github.com/hatch-work)
- Verified: no
- Category: AI
- Tags: ai, chat, documents, llm, knowledge-base

## What you get

Building blocks it uses (platform tools are installed first when the workspace does not have them yet):

- [Open WebUI](../apps/open-webui.md): A chat interface for AI models, with the history kept in Postgres.
- [AnythingLLM](../apps/anythingllm.md): A private AI workspace that answers questions from your own documents and websites, with chat, agents and per-workspace document sets, using the AI model you choose.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Apps**: Installs each app in your workspace: Open WebUI (chat), AnythingLLM (docs). One after the other, each as an app of its own, with its own space, first-run setup, admin login, address and backups.
- **Open WebUI**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **AnythingLLM**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. Each app is called by it and its part, such as private-ai-workspace-chat.
- **OpenAI API key** (`openai.api_key`): you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the template, not taken from the publisher's word.

- **Installs**: Open WebUI (app): Installed as an app of its own, with its own space, first-run setup, login and backups; AnythingLLM (app): Installed as an app of its own, with its own space, first-run setup, login and backups.
- **Your credentials**: OpenAI API key `openai.api_key`. You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: Open WebUI: yes, over HTTPS at `<app name>.<your domain>`; AnythingLLM: yes, over HTTPS at `<app name>.<your domain>`.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 2 GB memory, 2 GB disk; medium: 1 CPU, 4 GB memory, 10 GB disk; large: 2 CPU, 8 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Open WebUI: `/app/backend/data`, 2 GB on small, 10 GB on medium, 30 GB on large (makes its own session key, kept in the secret store); AnythingLLM: `/app/server/storage`, 10 GB on small, 30 GB on medium, 100 GB on large (makes its own jwt secret, sig key, sig salt, kept in the secret store).
- **AI tools**: 11 tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Open WebUI**: `ghcr.io/open-webui/open-webui:v0.13.5`, pinned by digest `sha256:e0dc5a8bf5c71cadf339d1e7b9408b357da75fb2854f82cad57a1609fadf2a22`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **AnythingLLM**: `docker.io/mintplexlabs/anythingllm:1.20.0`, pinned by digest `sha256:3e2b7bc8eb0f73a130fc575f1372bd4e7189e399a63c037497fc183c141fc0ae`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

11 tools: 5 read, 6 write.

Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.

### Apps read (read)

Needs the right `apps:read`. 5 tools.

#### `apps.list`

List the apps on this stack: name, recipe, version, size, state and addresses. A removed app whose data is kept is listed with data\_kept: its data stays until it is removed again with purge. One removed with its data is not listed.

No inputs.

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.list",
    "arguments": {}
  }
}
```

#### `apps.get`

One app's state, addresses, recipe, size and settings, and which credentials are bound (never their values). For a site built from its own code (a template install), build is the newest build of its repository: state (queued, running, succeeded, failed, cancelled), commit, and for a failed one the end of its log in log\_tail; next says what to do. Check it after sites.upload or a push. An install whose setup stopped has state needs-setup: message says why, in words to show the person, and next what you do about it.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.get",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.allow_from`

Read or set who can reach an app's addresses: anyone, only the networks listed (a client's office, for example), or only through the team's private network (private\_network, which needs the network on with a connector or VPN device: network.status). With only name it reads the setting. With mode it sets it: networks with allow\_from replaces the list, networks alone keeps it, and an empty allow\_from means nobody yet. The app is deployed again to apply it, so a stopped app must be started first. Ranges wider than /8 (IPv4) or /16 (IPv6) are refused; only a team admin's key or token may change it. Anyone else gets a plain 403 page, and a sleeping app is not woken for them. Every change is kept in the app's history.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `allow_from` | array of object | optional | With mode networks: the networks that may reach the app, replacing the list. A network is an address (203.0.113.10) or a range (203.0.113.0/24, 2001:db8::/48), with a label such as Head office. |
| `mode` | one of anyone, networks, private\_network | optional | Leave out to read who can reach the app. anyone: every network. networks: only the networks in allow\_from; with none listed, nobody can reach it. private\_network: only through the team's private network (its office connectors and people's VPN devices, network.status), with no allow\_from. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.allow_from",
    "arguments": {
      "name": "<name>",
      "allow_from": [{
        "cidr": "<cidr>",
        "label": "<label>"
      }],
      "mode": "anyone"
    }
  }
}
```

#### `apps.access`

Read or set who can open an app: anyone with its address, or only your team's members after they sign in with Hatchyard, either everyone on the team (member\_scope team) or only the people listed by email (member\_scope listed). Team admins can always open it. With only name it reads the setting. member\_scope and members change who on the team and apply at once; changing access deploys the app again, so a stopped app must be started first. The parts an app must keep open (webhooks, a tracking script, public forms) stay open. Only a team admin's key or token may change it, and every change is kept in the app's history.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `access` | one of anyone, members | optional | Leave out to read who can open the app. anyone: anyone with its address. members: only your team's members, after they sign in with Hatchyard. |
| `member_scope` | one of team, listed | optional | With members access: team lets everyone on the team in; listed lets in only the people in members (with nobody listed, only team admins). Left out, it stays as it is; a private app starts with team. |
| `members` | array of string | optional | The email addresses of the team members who may open it when member\_scope is listed, replacing the list. Team admins can always open it. Not with members\_add or members\_remove. |
| `members_add` | array of string | optional | Email addresses to add to the list, as it is when saved. |
| `members_remove` | array of string | optional | Email addresses to take off the list, as it is when saved. With member\_scope listed, taking off the last person leaves team admins only. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.access",
    "arguments": {
      "name": "<name>",
      "access": "anyone",
      "member_scope": "team",
      "members": ["<members>"],
      "members_add": ["<members_add>"],
      "members_remove": ["<members_remove>"]
    }
  }
}
```

#### `apps.incidents`

The times an app's public address was not answering, newest first: when each started and ended (no ended\_at: still open), why (cause: not\_found, server\_error, client\_error, timeout, tls, dns, refused or no\_deploy), a sentence saying what was seen, the last HTTP status and how many checks failed. Hatchyard checks each running app's address every minute; three failed checks in a row open an incident and two good ones end it. Ended incidents are kept 90 days.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `app` | string | optional | The app's name; leave out for every app |
| `open_only` | boolean | optional | Only the incidents still open: the address is not answering now |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.incidents",
    "arguments": {
      "app": "<app>",
      "open_only": false
    }
  }
}
```

### Apps deploy (write)

Needs the right `apps:deploy`. 5 tools.

#### `apps.install`

Install an app from a recipe, or install again an app that was removed. Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze. Secret settings (such as an admin password) go in secrets: they are stored sealed and never shown or logged. Your team may keep secret values out of AI chats: then they are refused, and the person enters them in the console on the app's page. Credentials from the team's vault are never passed here: a recipe that needs one installs only after a person binds it in the console.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name: lower-case letters, digits and dashes |
| `recipe` | string | required | The recipe to install, such as uptime-kuma |
| `config` | object | optional | The recipe's plain settings, by name |
| `secrets` | object | optional | The recipe's secret settings, by name, such as admin\_password. Write-only: never shown or logged. |
| `size` | one of small, medium, large | optional | How much CPU, memory and disk it gets; small when left out |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.install",
    "arguments": {
      "name": "<name>",
      "recipe": "<recipe>",
      "config": {},
      "secrets": {},
      "size": "small"
    }
  }
}
```

#### `apps.set_secret`

Set one secret setting of an app, such as admin\_password: the value is stored sealed and never shown or logged. An app that is installed is deployed again to take it. Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze. Your team may keep secret values out of AI chats: then they are refused, and the person enters them in the console on the app's page.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `app` | string | required | The app's name |
| `name` | string | required | The secret setting's name, such as admin\_password |
| `value` | string | required | Its value. Write-only: never shown or logged. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.set_secret",
    "arguments": {
      "app": "<app>",
      "name": "<name>",
      "value": "<value>"
    }
  }
}
```

#### `apps.restart`

Restart a running app: its pods are replaced and it keeps running.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.restart",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.stop`

Stop an app until it is started again: it uses no CPU or memory, its address says it is stopped, and its data and backups stay. Refused while other apps use it.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.stop",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.start`

Start an app that was stopped. Nothing happens for an app that runs.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.start",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

### Apps admin (write)

Needs the right `apps:admin`. 1 tool.

#### `apps.remove`

Remove an app, or a template install made with templates.install (the ArgoCD applications it made go first; its Git repository stays; one made in the console is removed there). With purge its data is deleted at once; without, its data is kept until it is removed again with purge. A removal waits for approval, unless you act as an admin, then goes live at once, outside the change windows but never during a freeze. An install that only waits for its own change is removed all the same (that change is closed); one that is building or being set up is refused with what it is doing and what to do.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `purge` | boolean | optional | Delete the app's data at once. Without it the data is kept until the app is removed again with purge. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.remove",
    "arguments": {
      "name": "<name>",
      "purge": false
    }
  }
}
```

## Links

- Source code: [https://github.com/hatch-work/hatchyard/tree/main/templates/private-ai-workspace](https://github.com/hatch-work/hatchyard/tree/main/templates/private-ai-workspace)
