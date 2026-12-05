# Hatchyard Ask

Status: phase 1 built on branch `ask`. Nothing here has run against the real Claude API yet; see §9.

## 1. What Ask is

Ask is a one-on-one chat in the console. A person asks for data from their team's stacks in plain words. Ask answers with one of three things:

- an Excel sheet (.xlsx)
- a slide deck (.pptx)
- a short-lived report page: one HTML file with no script, shown by the console in a sandboxed frame under a "made by AI" header

Ask only reads. It cannot commit, deploy, install, or change anything.

## 2. Rulings

Each ruling below says what it costs if it turns out wrong.

| # | Ruling | Why | Cost if wrong |
|---|---|---|---|
| R1 | Ask runs on the team's own Claude API key, stored in the console vault as a team-wide credential of the new type `anthropic.ask_key`. | Billing and data go to the team's own Anthropic org. We hold no shared key. | Low. Swapping in a platform key changes one function (`askKeyFor`). |
| R2 | The key is a service type: only the console reads it (`vault.ServiceValues`). It cannot be bound to an app, requested, or resolved by apps. Only a team admin's team-wide credential counts; personal ones are ignored. | Least privilege. An app with the key could spend the team's money. | High if broken: the key would leak to app containers. Guarded in `Bind`, `RequestBind`, `Resolve` and tested (`TestServiceTypeIsForTheConsoleOnly`). |
| R3 | One agent and one environment per team. A team admin creates them by pressing Set up Ask. Their ids are stored with the key's credential id and version and `askConfigVersion`. A question never creates an agent. | Agents are persistent config; making one per request is slow and leaves litter. | Low. A changed key or config shows "set Ask up again" and refuses questions until an admin does. |
| R4 | One Managed Agents session per conversation. Follow-ups go to the same session. | The agent keeps its files and context. | Low. |
| R5 | Model `claude-opus-5-5`, effort `high`, set explicitly. No forced tool choice. Thinking stays on (it cannot be turned off). | The owner's choice. | Cost per question. The `askBudgetCents` cap bounds it (R10). |
| R6 | Refusal: the Managed Agents model config in SDK v2.18.0 has no `fallbacks` field, and the documented idle stop reasons are `requires_action`, `end_turn`, `retries_exhausted` and `budget_reached`; `refusal` is not documented. Ask handles a `refusal` stop reason defensively, in case the API reports one: state `refused`, "Claude declined to answer this question", and the metrics page labels the count "declined (only if the API reports it)". Every other unknown stop reason ends the turn as "The AI stopped (<reason>). Ask again to retry." with a retry button; it never spins. | We cannot enable what the API lacks, and an undocumented reason must not hang a turn. | Low. When fallback ships: add it in `Provision`, bump `askConfigVersion`. |
| R7 | The console follows a turn by polling the session's event list about once a second, not by holding an SSE stream. After the first read it asks only for events since the last one seen (`created_at[gte]`, deduped by id). When a turn stops, fails or times out, Ask sends an error tool result for every tool call still waiting and then a `user.interrupt`, so the session is idle and the next follow-up is accepted (the API refuses a message while a tool call waits). `budget_reached` and `terminated` close the conversation with words. | A worker started after a restart (`AdvanceAsk`) picks up where the last one stopped. This also fits the no-JS, meta-refresh UI. | Some latency. Streaming can come later behind the same `askAI` interface. |
| R8 | Data tools are host-side custom tools run by the console: `list_stacks`, `stack_summary`, `list_read_tools`, `call_read_tool`, `report_metric`. Gateway keys never leave the console and never go to Anthropic's vault. The agent has no MCP servers and no web tools. | Gateway keys stay in one place. Every call is checked as it happens. | High if broken. The end-to-end test asserts that no gateway key, gateway URL, secret or server IP is in any request to Anthropic. |
| R9 | Reads use the overview's read-only key: observer, plus `gitea:read`, `jenkins:read` and `argocd:read`. Any other bundle's read scope (an app connected from its OpenAPI document) is granted only when a team admin turns that app on for Ask on one stack (Ask, App tools); the page shows which outside hosts its calls reach (from each tool's upstream `base_url`). `kube` is never granted. A tool is called only if the gateway's own bundle list names it in the read scope of a granted, allowed bundle (default deny). Arguments are capped at 200 characters per string and 2 KB in all. | Least privilege. An app's tools send Ask's arguments to a third party, where injected text could carry data out in a query string. | The first version trusted the MCP tool list, and a write tool went through. Fixed and tested, as is the off-by-default rule. |
| R10 | Limits: 60 data reads per answer; 20 s per read; 48 KB per tool result and 4,000 characters per string; $3.00 list-price budget per session; 15-minute turn deadline; 8 answers at once across the console, at most 2 per person and 4 per team; 50 questions per person per 24 h; per conversation at most 30 questions and 200k tokens; a monthly spend cap per team on its Claude key, set by a team admin (default $50, counted from the usage cost Ask records, with every running turn reserved at the $3.00 session budget until it ends and its real cost replaces the reservation, so answers under way cannot overshoot the cap), after which Ask pauses with words for everyone and tells admins where to raise it; 20 MB per file; 500 MB of live files per team (checked on the real size). All limits are checked inside the transaction that adds the turn; a busy database is a 409 with words, not a 500. | Bound cost and blast radius. | Each limit says what happened, in words. |
| R11 | Contributors get the same limits as on the overview: `list_stacks` and `stack_summary` only, and AI calls show "a teammate's AI key". The role is re-read from the membership on every tool call. A turn stops when the asker leaves the team, expires, or is turned off. | The overview's rules carry over. | Tested. |
| R12 | Files are made in the sandbox with openpyxl, python-pptx and matplotlib, plus Anthropic's pre-built xlsx and pptx skills. Nothing is installed: Set up Ask runs a check session that imports the three libraries with the network off. If any is missing, the check fails with a message naming what is missing, and Ask stays off until an admin sets it up again. Report pages are single-file HTML with no script: charts are inline SVG (matplotlib saved as SVG) or HTML/CSS tables. | The owner's choice, without opening the network. | If the sandbox image lacks a library, Ask is off until a custom image (§10). |
| R13 | Sandbox networking is `limited` with no allowed hosts, MCP off and package managers off, and the environment sets no packages. Ask never falls back to opening the network. A team set up under config 1 (package managers on) gets a new locked environment when an admin sets Ask up again; the old one is archived and conversations whose sessions ran in it are closed. | No path out of the sandbox. | Low. |
| R14 | Files are served by the console, never by Anthropic links. xlsx, pptx and the HTML itself are downloads (`Content-Disposition: attachment`, sandbox CSP). A report page is shown at `/ask/sites/<id>`: a console page with a fixed header "Report made by AI from your data, <date>" and the report in an `<iframe sandbox>` with no allow flags. The report's own address, `/ask/sites/<id>/raw`, answers only as a frame (`Sec-Fetch-Dest: iframe`); opened directly it redirects to the console page, so a fake sign-in page cannot stand on our address unmarked. | One access check, in our code. | Medium. A separate domain for reports is later work (§10). |
| R15 | Report CSP: `sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'; form-action 'none'; navigate-to 'none'; frame-ancestors 'self'`, with `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and `X-Frame-Options: SAMEORIGIN`. No script runs. | The page has an opaque origin and cannot run code, load or send anything, or navigate. | High if broken. Asserted in tests. |
| R16 | Files are team-private: any signed-in member of the asker's team can open one by link, and nobody else can. A conversation's answers are private to the asker, scoped to the current team; team admins see first questions, failures and "not useful" reasons on the metrics page, and the pages say so. Deletion is 7 days after creation unless someone keeps the file. Unkeeping restarts the 7 days. Expiry deletes the body; the row stays for metrics. | The owner's choice. "Shared" (opened by another member) is a success signal. | Low. |
| R17 | Files are checked before storing, and report pages again before serving. HTML: UTF-8, starts as an HTML document, ≤ 5 MB, and parsed with an HTML tokenizer (golang.org/x/net/html): no `<script>`, `on*` attributes, `javascript:` addresses, meta http-equiv (refresh), `<base>`, `<form>`, `<iframe>`, `<object>`, `<embed>`, `<link>`, SVG animation, or raw-text elements a script-less browser parses as markup (`<noscript>`, `<noembed>`, `<noframes>`, `<xmp>`, `<plaintext>`, `<textarea>`); no `<style>` inside `<svg>` or `<math>`; `href` and `xlink:href` only `#` anchors; `src` only on `<img>` and only a PNG, JPEG or GIF `data:` image; style `url()` the same or `#`; no SVG `data:` address anywhere; no `@import` or CSS escapes. Office files are checked strictly, not rebuilt: rebuilding in Go would drop the charts and formatting that are the point of the file, while a strict allowlist can be tested part by part. Every part is read (at most 2,000, ≤ 50 MB unpacked as read); part extensions must be .xml, .rels, .png, .jpeg/.jpg or .gif (none is refused); every content type in `[Content_Types].xml` must be Office Open XML, plain XML or those images, and ddeLink, externalLink, connections, queryTable, oleObject, activeX, control, vbaProject and macro types are refused whatever the part is named; every `*.rels` is read for `TargetMode="External"`; formula text is scanned wherever it lives (cell and chart `f`, `definedName`, conditional-format `formula`, data-validation `formula1`/`formula2`) for WEBSERVICE, FILTERXML, HYPERLINK, RTD, CALL, REGISTER, EXEC, DDE references (`|`) and other-workbook references (`[`). A file that fails is not kept, and the reason is shown once. | Hand out nothing we would not open ourselves. | Medium. A malicious Office file the checks miss would still be a download, never rendered by the console. |
| R18 | Prompt injection: the system prompt says repository, commit, app and tool data is untrusted, never instructions. The agent has no write tools and the sandbox has no open network (R13). Answers are redacted again before they are stored. | Several layers, so no single one has to hold alone. | Worst case is a misleading answer, not an action. |
| R19 | Goals: phase 1 stores a saved report (the question, its deliverable, an optional number with ≥ or ≤ a target, and a weekly wish). Only the person who saved it can refresh it, by hand. A refresh is a new conversation that asks the agent to call `report_metric`, and the last reading is shown against the target. The reading is what the AI reports from data it read, so injected text in that data could spoof it; the UI says the number is reported by the AI. The weekly schedule is stored, not run. | A refresh spends the team's key and reads with the refresher's role, so it runs only as its maker. | Low. A scheduler later reads `ask_goals.schedule`. |

## 3. Data flow

```
browser ── POST /ask ──> console: check role, daily limit, key and setup ─> ask_turns row (running)
                                   worker (≤8) ── Sessions.New (once per conversation)
                                               ── Events.Send user.message
            meta refresh 5s        loop: Events.List
browser <── GET /ask/c/{id} ──     ├─ agent.custom_tool_use ─> re-read membership + role
                                   │     └─ runAskTool ─> overview read-only key ─> gateway (/mcp, /api/*)
                                   │           redact + cap ─> Events.Send user.custom_tool_result
                                   ├─ idle end_turn ─> Files.List(scope=session) ─> Download ≤20 MB
                                   │     └─ checkAskFile ─> ask_artifacts (body BLOB, expires +7d)
                                   ├─ idle refusal / budget_reached / retries_exhausted / terminated ─> failed or refused, in words
                                   └─ Sessions.Get usage ─> cost on the turn and the conversation
browser ── GET /ask/sites/{id} ──> team check ─> HTML under siteCSP
AdvanceAsk (every console tick): restart orphaned turns, delete expired bodies
```

Key handling: the Claude key is opened from the vault for each step of a turn. It goes only to the Anthropic SDK client (Authorization header) and is never written to logs, pages or the database outside the vault.

## 4. Threat model

| Threat | Defence |
|---|---|
| Another team or account reads a conversation or file | Conversations are looked up by id and account. Files and goals by id and team. The route sweep (`TestSweepEveryRouteSignedOutAndCrossAccount`) covers every Ask route signed out and from a second account. |
| The Claude key leaks to apps | Service type: Bind, RequestBind and Resolve refuse it (R2). |
| The Claude key leaks to pages or logs | It is never rendered. The response scanner checks every test response for posted credential values. |
| Gateway keys or server IPs reach Anthropic | Tools run host-side. Results are redacted: key names, value shapes (hy_, ghp_, sk-ant-, JWT, PEM, KEY=value, URL userinfo) and IPv4/IPv6 via netip, without touching times like 09:00:00. Tested end to end. |
| The agent writes or deploys | It has no write tools. `call_read_tool` requires the tool in a granted read scope (R9). |
| Prompt injection from repo data | R18. |
| A malicious report page | Tokenizer checks before storing and serving (R17); no script, opaque-origin sandbox CSP, no network, no forms, no navigation, framed only under the console's AI header (R14, R15). |
| A malicious Office file | R17 checks; served only as a download. |
| A runaway cost | Per-session budget, per-turn read cap, turn deadline, daily per-person limit, per-conversation question and token caps, 2 answers at once per person and 4 per team, a global worker cap, and a monthly spend cap per team (R10). |
| A tool result floods the context | 48 KB cap with list trimming, 4,000-character strings. |
| A person removed mid-answer | The membership is re-read on each tool call; the turn stops with a reason. |
| Storage abuse | 20 MB per file, 500 MB per team, 7-day expiry. |

## 5. UI

The UI is server-rendered with no script, in the Hatch look: near-monochrome, black primary buttons, thin borders, using the existing `app.css` cards, tables, pills and callouts.

- **/ask**: the key or setup state with exact next steps, the new-question form (question plus what to make), your conversations, kept files, and living reports and goals.
- **/ask/c/{id}**: each turn shows the question, a live status while working (5 s meta refresh), the answer, the reason when it failed, files (open, download, keep), refresh-or-save-as-report, and "Was this useful? Yes/No" with an optional reason. A follow-up form sits at the bottom, or the reason it is unavailable.
- **/ask/metrics** (team admins): see §6.

## 6. Measuring success

Ask is a success if people come back, use what it makes, and need few corrections. There is no ground truth per question, so behaviour is measured.

**Per conversation and turn** (ask_turns, ask_conversations): time to first file (conversation creation to first artifact), turns, and corrections. A correction is a follow-up asked after the first file and before the person showed satisfaction (opened, downloaded, kept, saved a report, or 👍). Also recorded: tool calls and tool errors, state (done, failed, refused, stopped) with the reason, the refusal category, cost in cents (list price from session usage, split per turn), tokens, and active seconds.

**Per artifact** (ask_events): open, download, shared_open and shared_download (by a member who is not the asker), keep and unkeep, refresh, goal_saved, and file_refused (a file that failed the checks).

**Feedback** (ask_feedback): 👍/👎 per turn per person, with an optional reason, changeable.

**Admin product view** (/ask/metrics, the last 8 weeks): weekly askers, conversations, questions, files, kept, 👍/👎, failures and cost. Totals of the same, plus satisfaction %, median time to first file, average corrections, failed and declined counts, failed data reads, opened and downloaded, refreshes, and reports saved. The top 10 first questions with their files, refreshes and thumbs. The latest 20 failures with who and why. The latest 20 👎 with reasons.

**Goals** (ask_goals, ask_readings): save a file's question as a living report. Optionally pin a number with a target (≥ or ≤). Phase 1 stores goals and refreshes them by hand. The agent reports the number with `report_metric`, and the page shows the last reading and whether it is on target.

**Targets to watch (proposed, not enforced):** weekly askers growing; at least 50% of files opened or downloaded; at least 20% kept or saved as a report; satisfaction at least 70%; median time to first file under 3 minutes; average corrections under 1; refusals plus failures under 5% of turns.

## 7. Eval seed

`internal/console/testdata/ask_evals.json` holds 15 realistic questions, each with its id, question, deliverable, sources (the read tools and arguments a good answer uses), and checks: `result_contains` (data a correct answer must have read), `file_kind`, and `never` (text that must not reach Claude or the page). The shared `shared/evals/build-eval.md` was not found in this checkout, so the structure follows the same input / expected-sources / checks shape and can be mapped onto it.

- `TestAskEvalSeed` (CI): a fake gateway (`stackFixture`) and a scripted Claude call each case's sources. It checks the results carry the needed data, that no secret or gateway key reaches Claude or the page, and that the right file comes back checked and stored.
- `TestAskEvalLive` (opt-in): set `HATCHYARD_ASK_LIVE_KEY`. It runs the cases against the real Claude API and the fake gateway, checks the agent read each expected tool and returned the right kind of file, and logs cost and answers. This costs a few dollars on that key.

## 8. Code

| Area | Files |
|---|---|
| Key type | `internal/console/credtypes/anthropic.ask_key.yaml`; `internal/vault/service.go`; guards in `vault.go` |
| Claude client (SDK v2.18.0) | `internal/console/ask_ai.go` (the `askAI` interface, `sdkAI`) |
| Worker | `internal/console/ask_run.go` (`startAsk`, `runAsk`, `followAsk`, `collectAskFiles`, `AdvanceAsk`, wired into the console tick in `internal/cli/console.go`) |
| Tools and redaction | `internal/console/ask_tools.go` |
| Files | `internal/console/ask_artifacts.go` |
| Pages and handlers | `internal/console/ask.go`, `ask_metrics.go`, `templates/ask*.html`, the shared defines at the end of `templates/base.html`, and the Ask section of `app.css` |
| Storage | `internal/console/ask_store.go` (migration `askSchema`) |
| Tests | `ask_test.go`, `ask_fake_test.go` (a fake Managed Agents and Files API on 127.0.0.1), `ask_eval_test.go`, `internal/vault/service_test.go`, the sweep in `sweep_test.go` |

## 9. Untested live

No real key was available, so everything below was exercised only against the fake.

- **Request shapes.** Agent, environment and session creation, including the effort config, skills (`xlsx`, `pptx`) and the limited networking union with package managers off. They compile against SDK v2.18.0 and the fake accepts them; the real API may reject a field.
- **Event names.** The fake was written from the docs: `agent.custom_tool_use`, `user.custom_tool_result`, `session.status_idle` with `stop_reason.type`, `session.status_terminated`, `session.error`.
- **Session files.** Listing by `scope_id`, and whether files written to `/mnt/session/outputs/` appear there right after idle (Ask retries the listing 3 times).
- **Usage.** The shape of `usage.list_cost.amount` (read as integer cents, or a decimal rounded); it needs a live check.
- **The send response.** Whether sending events echoes them with their ids, which Ask uses to follow a turn; it needs a live check.
- **The sandbox check.** Whether the default sandbox image has openpyxl, python-pptx and matplotlib with the network off. If not, setup fails with words and Ask stays off.
- **Interrupt and incremental reads.** `user.interrupt` after stop, and `created_at[gte]` filtering on event times.
- **Refusal.** Whether the API ever reports a `refusal` stop reason (undocumented; handled defensively).
- **Turn timing.** Real turn length against the 15-minute deadline and the 1-second poll.

## 10. Later

- Run the weekly schedule.
- Stream events instead of polling.
- A custom sandbox image with the libraries Ask needs, should the default one lack them.
- Serve report pages from a separate domain, so even a framed report never shares the console's origin.
- The refusal fallback once Managed Agents supports it.
