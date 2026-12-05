# Hatchyard Ask

Status: phase 1 built on branch `ask`. Nothing here has run against the real Claude API yet; see §9.

## 1. What Ask is

Ask is a one-on-one chat in the console. A person asks for data from their team's stacks in plain words. Ask answers with one of three things:

- an Excel sheet (.xlsx)
- a slide deck (.pptx)
- a short-lived analytics page: one HTML file the console hosts at a private link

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
| R6 | Refusal fallback: the Managed Agents model config in SDK v2.18.0 has no `fallbacks` field. Server-side fallback exists only on the Messages API. A refusal comes back as idle with `stop_reason: refusal` and `stop_details.category`. Ask records it as state `refused`, shows "Claude declined to answer this question (category: …)", and counts it on the metrics page. | We cannot enable what the API lacks. Refusals stay visible instead of silent. | Low. When the field ships: add it in `Provision`, bump `askConfigVersion`. |
| R7 | The console follows a turn by polling the session's event list (`Events.List`) about once a second, not by holding an SSE stream. | The list is complete every time, so a worker started after a restart (`AdvanceAsk`) picks up where the last one stopped and answers any tool call still waiting. This also fits the no-JS, meta-refresh UI. | Some latency and extra list calls. We can switch to streaming later behind the same `askAI` interface. |
| R8 | Data tools are host-side custom tools run by the console: `list_stacks`, `stack_summary`, `list_read_tools`, `call_read_tool`, `report_metric`. Gateway keys never leave the console and never go to Anthropic's vault. The agent has no MCP servers and no web tools. | Gateway keys stay in one place. Every call is checked as it happens. | High if broken. The end-to-end test asserts that no gateway key, gateway URL, secret or server IP is in any request to Anthropic. |
| R9 | Reads use the overview's read-only key: observer, plus `<bundle>:read` for every installed bundle with a read scope except `kube`. A tool is called only if the gateway's own bundle list names it in the read scope of a granted bundle. A tool the gateway merely lists is not enough (default deny). | Least privilege, with no trust in tool names. | The test caught exactly this: the first version trusted the MCP tool list, and a write tool went through. Fixed and tested. |
| R10 | Limits: 60 data reads per answer; 20 s per read; 48 KB per tool result (the longest list is halved until it fits) and 4,000 characters per string; $3.00 list-price budget per session; 15-minute turn deadline; 8 answers at once across the console; 50 questions per person per 24 h; 20 MB per file; 500 MB of live files per team. | Bound cost and blast radius. | Each limit says what happened, in words, to the person and to the agent. |
| R11 | Contributors get the same limits as on the overview: `list_stacks` and `stack_summary` only, and AI calls show "a teammate's AI key". The role is re-read from the membership on every tool call. A turn stops when the asker leaves the team, expires, or is turned off. | The overview's rules carry over. | Tested. |
| R12 | Files are made in the sandbox: openpyxl and python-pptx (pip packages in the environment, plus Anthropic's pre-built xlsx and pptx skills), and single-file HTML with inline SVG or canvas charts and no external loads. | The owner's choice. | — |
| R13 | Sandbox networking is `limited` with no allowed hosts, MCP off, and package managers on. Package managers are required whenever `packages` are set. | The packages must install. | Residual risk: PyPI and npm are reachable from the sandbox, a narrow exfiltration path for data the agent already holds. Accepted for phase 1. Removing it needs a custom image. |
| R14 | Files are served by the console, never by Anthropic links. xlsx and pptx are downloads (`Content-Disposition: attachment`, sandbox CSP). HTML is shown at `/ask/sites/<32-hex id>`. | One access check, in our code. | — |
| R15 | Site CSP: `sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'`, plus `Referrer-Policy: no-referrer`. There is no `allow-same-origin`. | The page gets an opaque origin, so it cannot read the console's cookies or storage or call it with the person's session. It cannot load or send anything. | High if broken: a page could act as the viewer. Asserted in tests. |
| R16 | Files are team-private: any signed-in member of the asker's team can open one by link, and nobody else can. Conversations are private to the asker. Deletion is 7 days after creation unless someone keeps the file. Unkeeping restarts the 7 days. Expiry deletes the body; the row stays for metrics. | The owner's choice. "Shared" (opened by another member) is a success signal. | Low. |
| R17 | Files are checked before storing. HTML must be UTF-8, start as an HTML document, and be ≤ 5 MB. xlsx and pptx must be zips with their core parts, with at most 5,000 entries and ≤ 200 MB unpacked, no macros (vbaProject, macroEnabled content types) and no external links. File names are reduced to `[A-Za-z0-9._-]`. A file that fails is not kept, and the reason is shown once. | Hand out nothing we would not open ourselves. | Medium. A malicious Office file the checks miss would still be a download, never rendered by the console. |
| R18 | Prompt injection: the system prompt says repository, commit, app and tool data is untrusted, never instructions. The agent has no write tools and the sandbox has no open network (R13). Answers are redacted again before they are stored. | Several layers, so no single one has to hold alone. | Worst case is a misleading answer, not an action. |
| R19 | Goals: phase 1 stores a saved report (the question, its deliverable, an optional number with ≥ or ≤ a target, and a weekly wish). Only the person who saved it can refresh it, by hand. A refresh is a new conversation that asks the agent to call `report_metric`, and the last reading is shown against the target. The weekly schedule is stored, not run. | A refresh spends the team's key and reads with the refresher's role, so it runs only as its maker. | Low. A scheduler later reads `ask_goals.schedule`. |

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
| A malicious analytics page | Opaque-origin sandbox CSP, no network, no forms, no framing (R15). |
| A malicious Office file | R17 checks; served only as a download. |
| A runaway cost | Per-session budget, per-turn read cap, turn deadline, daily per-person limit, global worker cap. |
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

- **Request shapes.** Agent, environment and session creation, including the effort config, skills (`xlsx`, `pptx`), the `packages.pip` list and the networking union. They compile against SDK v2.18.0 and the fake accepts them; the real API may reject a field.
- **Event names.** The fake was written from the docs: `agent.custom_tool_use`, `user.custom_tool_result`, `session.status_idle` with `stop_reason.type`, `session.status_terminated`, `session.error`.
- **Session files.** Listing by `scope_id`, and whether files written to `/mnt/session/outputs/` appear there right after idle (Ask retries the listing 3 times).
- **Usage.** The shape of `usage.list_cost.amount` (read as integer cents).
- **The skills themselves.** Whether pre-built skills plus pip packages install in a limited-network environment.
- **Turn timing.** Real turn length against the 15-minute deadline and the 1-second poll.

## 10. Later

- Run the weekly schedule.
- Stream events instead of polling.
- A custom sandbox image to drop package-manager network access.
- Per-team limits set by admins.
- The refusal fallback once Managed Agents supports it.
