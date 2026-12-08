# Langflow

Langflow is a visual builder for AI agents and flows: you drag blocks for
models, prompts, tools, vector stores and your data onto a canvas, connect
them, try the result in a playground, then call it from your own apps over
its API or as an MCP server. This recipe installs it with its own
PostgreSQL database next to it.

## After install

1. Sign in at `https://langflow.<your domain>` with the superuser name and
   the password you chose at install. Langflow made this account at its
   first start, before it served any page; sign-up is off, so nobody else
   can make an account.
2. Add your AI provider's key under Settings > Global Variables, or in a
   model block. Keys are saved encrypted in the database.
3. Open a starter project, or start a blank flow. Add other people under
   Settings > Admin Page.

## Good to know

- **The superuser password** you chose is used only at the first start.
  Change it later in Langflow; changing the install setting does nothing
  once the user exists.
- **API keys.** Make keys for your apps under Settings > Langflow API Keys.
- **Telemetry is off** (`LANGFLOW_DO_NOT_TRACK`).
- **Space.** Uploaded files and knowledge bases live in the app's volume:
  5 GB on small, 20 GB on medium, 50 GB on large.
- **MCP servers you add** to Langflow are started inside its pod (with
  `npx` or `uvx`), so they run with the same limits as Langflow itself.

Why it is not verified yet: it runs as the image's own user (1000), but we
have not run this version on a test workspace yet.

Licence: MIT.

## Tools

**What it offers your AI.** None yet. Your AI sees Langflow only through
the gateway's apps tools (status, logs, upgrade).

**Left out for now.** Langflow serves its API description at
`/openapi.json`, but its sign-in takes a form, not JSON, so the bootstrap
cannot sign in and make an API key for the gateway. (Langflow can also
accept one fixed key from its settings as the superuser; that would give
the gateway a permanent superuser key, which we chose not to do.) Good
candidates for later, read only: list flows and projects, and read a flow.

**Left out on purpose.** Running a flow (`/api/v1/run/...`, the build and
responses endpoints), because a flow runs Python code inside the pod;
creating or changing flows and components, for the same reason; code
validation; the AI assistant that writes components; global variables and
API keys (they hold your keys); users; MCP server settings (they start
programs); file uploads and deletes.

**Running code, by design.** Langflow runs the Python code of its
components, including custom ones people write, inside the Langflow pod.
That pod has no Kubernetes credentials (no service account token) and
every Linux capability dropped, and the app's space has Hatchyard's default
network policy: it can reach the internet, but not your other apps, the
workspace's own services, private networks or the cloud metadata address.
Langflow itself does not isolate its users from each other, so give
accounts only to people you trust with everything in it.

**How they are tested.** There are no tools, so there is nothing to test.
The recipe itself is checked by `hatchyard recipe check` and the
shipped-catalog tests in CI.
