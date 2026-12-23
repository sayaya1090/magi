# Council evidence preparation and final reports

The council needs fresh evidence without repeatedly rebuilding its entire input. The main model also should not repeat a final report after the council accepts it. These changes address both paths. They do not guarantee cache hits or remove the panel's second, closing judgment.

## Final report contract

Write the user-facing report before calling `council{complete:true}`. `report_ready` defaults to true: on acceptance, the loop runs its normal finish checks and records `turn.finished` without another main-model generation. Report length is irrelevant. If no assistant report exists in this turn, the loop produces a closing answer once after acceptance. Set `report_ready:false` explicitly when the existing text is not the final answer. Rejection still allows further work. Stop hooks, arriving handoffs and the existing finish checks may reopen work even after acceptance.

## Shared evidence prefix

`councilPrefix` builds a chronological journal from this turn's persisted events: user requests, tool results with their arguments, assistant claims, plan updates and previous council judgments. A new event is appended after the old entries. Previous judgments are labelled as judgments, not execution evidence. The current review snapshot follows the journal and continues to include fresh workspace observations, unresolved objections and the latest report. It supersedes historical state.

If the main context window is unknown, the journal limit is 64 KiB. Otherwise MAGI takes 80% of the window at two bytes per token, reserves 64 KiB for the review and applies a 16 KiB floor. Each entry is limited to 4,000 bytes. Overflow removes the oldest entries, which changes the cache prefix. A new turn starts a new journal. All lenses use the same minimal system instruction; detailed judging instructions follow the current snapshot. The panel's closing call retains the original exchange. Different models cannot share KV state, and backend retention policies determine whether a prefix survives until the next call.

## Read-only review subagents

Interim and final reviews each start a private conversation. Three lenses on the same backend share a panel. Reviewers on different backends investigate independently. They answer directly when the journal suffices. To resolve a question that could change the judgment, they can use workspace `read`, `grep`, `glob`, `list` and turn-scoped `recall_context`. For example, `result-42#L3-6` retrieves lines 3 through 6 of logged result 42 and `result-42#find=timeout` returns matches with one neighboring line on either side. Recall uses the turn snapshot at review start. Workspace reads see live files.

Interim reviews can make one lookup. Final panel members, retries and closing votes share three tool calls. Long replies retain about 8 KiB across both ends. Calls requiring approval or hooks are unavailable. Interim continuations share the deadline and subtract reported generation tokens from the output allowance. Each tool round can add inference cost.

Preparation and review use the same ordered tool definitions. Tool exchanges stay inside that review, outside the main log and subsequent prefixes. Interim findings still need verified quotes from recorded evidence.

## Background preparation

For gateways that support explicit cache boundaries, judging requests mark the end of the evidence prefix with `cache_control`. The fresh review snapshot stays outside that boundary. Disabling caching preserves the original string message.

The following steps apply to native preparation. The default hybrid review replaces native preparation.

One worker per top-level, non-workflow turn receives notifications after events are persisted. It coalesces notifications for 1500 ms and prepares the latest prefix. Each preparation request has a 30-second timeout. A build or test tool gives it an opportunity to prepare earlier evidence while the main model is idle. The build's own result can only be prepared after that result exists. Preparation makes no judgment and cannot veto completion. Unsupported providers return `ErrCapabilityAbsent`; there is no fallback generation request.

`MAGI_COUNCIL_PREFILL` defaults to `auto`. Automatic detection uses a read-only `/props` request and requires native server properties (`total_slots`, `chat_template`, `default_generation_settings`); an unsupported gateway receives no preparation completion request. Detection is cached per endpoint. `off` or `0` disables preparation API requests, and `llama.cpp` selects the native API without detection. `-no-cache` also disables native preparation. Explicit native mode requires every affected provider to be a compatible llama-server using the same chat template as its chat endpoint. Ollama and hosted OpenAI-compatible gateways without these native APIs are skipped.

The native path uses `/apply-template` and `/completion`. The server renders its own chat template, and preparation stops inside the evidence message before its closing role markers. The completion request sets `n_predict:0`, `cache_prompt:true` and `stream:false`. A response containing generated content is an error.

`MAGI_COUNCIL_PREFILL_PREEMPT` defaults to `0`: in-flight preparation may finish, while new preparation waits for foreground requests. Set it to `1` when shared resources make that remaining work delay the main model; foreground requests through the same client then cancel preparation. Already processed work is not refunded, and retaining partial KV state depends on the server. Neither policy controls other clients, other processes, server scheduling or cache eviction. Repeated preparation of the same unchanged prefix is skipped; a busy provider is retried after 250 ms. Turn cancellation stops the worker.

## Interim review during a turn

With council enabled and all members using the same provider and model, background reviews default to 12 new results or four minutes. Reviews incur additional model calls. Set `MAGI_COUNCIL_PROGRESS=off` to disable interim reviews while retaining final deliberation. Set `council_review_prefill = false` under `[llm.profiles.<name>]` to disable background reviews for that profile.

Set `MAGI_COUNCIL_PROGRESS=1` to select count-based checks. During a top-level agent turn, MAGI asks the first council member's backend to check direction, alternatives and blind spots together. It waits for 12 foreground tool results before the first check and 24 more before a second. A delivered observation ends the checks for that loop. Count-based checks run synchronously before the next main request.

All interim schedules share the final panel’s cumulative journal and reasoning setting. New results determine when to check and which evidence can justify an observation. Earlier results remain in the journal within its size limit. Each review allows 210 seconds and requests up to 4,096 tokens including reasoning. The prompt asks for one brief pass over the latest evidence and an immediate verdict. The token limit leaves room for reasoning. Check cached input against provider usage. The `council_progress` event reports history mode, bytes, time and delivery status.

Only a finding with quotes from the active goal or an assistant claim and a recent tool result is recorded before the next model request as a persisted `ActorSystem` (`ID: "council"`) `TypePromptSubmitted` note in the session log. Reconstructed history delivers it to the model as a `RoleSystem` message and surfaces it across clients and `--resume`. The observation has no vote and stays out of the council evidence journal (`councilPrefix`). Final review still reads the recorded evidence.

Interim and final reviews wait up to six seconds for an in-flight preparation that matches the beginning of their journal. This counts toward the interim deadline. They skip queued work and divergent history. `MAGI_COUNCIL_PREFILL_PREEMPT=1` bypasses the wait.

## Batch reviews every 3½ minutes

Set `MAGI_COUNCIL_PROGRESS=batched` to use 210-second batches. Mixed panels, `-no-cache` and `MAGI_COUNCIL_PREFILL=off` or `0` disable background reviews.

The first foreground tool result starts a 210-second timer. Later results join the batch without resetting it. One background reviewer checks all three lenses using the cumulative journal followed by the goal and instructions. Previous interim questions and answers stay out of the next journal. The background request allows 210 seconds and requests up to 4,096 tokens for reasoning and the answer combined. The visible JSON limit stays at 1,024 bytes. A response cut off at the token limit is recorded as `truncated` and discarded, even if its JSON parses. A deadline expiry is recorded as `timeout`. The same evidence checks apply. A validated observation is consumed once before the next main request and persisted as a `council` system note (non-user system notes do not mark queued observations stale). Final deliberation or turn cancellation stops the worker. Idle periods generate no repeat requests.

Batching replaces native preparation and the count-based interim checks on that route. A longer interval can reduce calls while adding more new evidence per call. Compare uncached input and elapsed time alongside the hit rate.

Cumulative reviews inherit the reasoning setting of the final panel. Some templates insert that setting before the system message. Changing it can invalidate the entire cached journal. Explicit prefill memory guard refusals use the bounded main request retry budget. Genuine context overflow still triggers compaction.

## Review after 12 results or four minutes

Leave `MAGI_COUNCIL_PROGRESS` unset or set it to `hybrid`. The same routing and cache restrictions as batched reviews apply. A single background worker checks the cumulative journal after 12 new foreground results or four minutes from turn start or the previous request, whichever comes first. New results do not reset the clock. If the deadline passes without evidence, the first new result triggers the review. Results arriving during a review wait for it to finish.

Checks continue after a finding, without the two-check cap. The worker stops at final deliberation or turn cancellation. The `council_progress` event reports `history=hybrid` and `trigger=count` or `trigger=timer`. Four minutes leaves a nominal minute for a five-minute cache lifetime. Eviction, scheduling and backend policy can still prevent reuse.

## Verification and measurement

The `phase` field in `council usage` logs separates preparation (`prefill`), interim review (`interim`) and final review including closing calls (`final`). MAGI adds usage reported by a dedicated preparation endpoint to the session and process totals. Some adapters generate a short acknowledgment, so include those output tokens when comparing costs. Divide the sum of cached tokens by the sum of input tokens for requests that reported cache usage. Count requests with missing data separately.

HTTP contract tests check zero-generation requests, template suffix removal and foreground cancellation. Council adapter tests compare the prepared prefix with the actual judging request and its closing call. Core tests cover chronological judgments, turn isolation and short final reports ending without another model call. These tests do not establish cache hits or speed on a real model.

Council stream logs report first-token wait, total duration and cached tokens when the provider supplies them. First-token wait includes network and queueing, so it is not pure prefill time. Compare those measurements on the actual backend before claiming a latency improvement. Run the full Playwright transcript harness alongside the Go checks when changing this path.

Each `magi.analyze` call writes one line to the daemon log, whether or not `MAGI_DEBUG` is set: `magi: analyze usage plugin=engram label=reflection input=... output=... cached_tokens=... elapsed=... status=ok`. Engram labels its calls `facts`, `reflection`, `dream` and `reconcile`. `unreported` means the backend said nothing, which is different from a reported 0. The line reads the same usage event as `magi.analyze_measured`, and no real-backend run of it has been checked yet.

### Measured on the `claudecode` backend (2026-11-09)

These figures come from two days of Claude CLI session files and the magi daemon log. The session folder is shared between workspaces, so other projects' calls may be included. No model was called to collect them.

| Call | Calls | Cache written | Cache read | Read share |
|---|---:|---:|---:|---:|
| Main conversation | 344 | 11,002,908 | 74,330,476 | 87.1% |
| Council closing call | 21 | 119,771 | 989,620 | 89.2% |
| Council first call | 64 | 2,688,418 | 530,166 | 16.5% |
| Engram reflection | 10 | 383,609 | 2,855 | 0.7% |
| Engram facts (classified by input form) | 6 | 290,606 | 5,416 | 1.8% |
| Engram dream | 1 | 6,481 | 0 | 0% |

The closing call's hits are not reuse between rounds. It continues the panel call's exchange (`panel.go`), and in the four rounds after the 2026-11-09 05:22 restart its reads (38,340, 40,700, 58,112, 28,921) equal what that panel call had just written. Those four panel calls read 0.

Engram facts calls had a low 1.8% cache read ratio because the skill digest took 73–92% of the input and long intervals (13 calls spaced 240+ minutes apart read 0 cache tokens) made caching ineffective. To eliminate this bloat, facts calls now omit skill digests by default (`include_skills=false`). When explicitly enabled, it sends a summary list (name, one-line description, usage tally) for all skills, while inlining full bodies only for top-k relevant skills (skills loaded this turn plus vocabulary overlap with the conversation window, default k=5), and updates to existing skills whose bodies were not provided are rejected to protect human edits. Similarly, council deliberations now omit the full text of skills opened during the session (`Guidance`, ~9k chars) by default (`MAGI_COUNCIL_GUIDANCE=0`) to keep panel prompts compact. Furthermore, because `EvidencePrefix` already contains the chronological history of tool outputs and prior verdicts, council deliberations now omit redundant recent tool outputs (`turnToolEvidence`) and prior objection summaries (`priorCouncilObjections`) from the un-cached snapshot `Actions` block by default (`MAGI_COUNCIL_DEDUP=1`), reducing dynamic prompt size by approximately 15–20 KB. Setting `MAGI_COUNCIL_DEDUP=0` restores the legacy duplicate injection.

In measurements taken before the fix, preparation did not reach the judging call on this backend. Counted separately, 32 preparation calls wrote 418,891 tokens and read 494,139, and that read total was not split by session. Of the 31 CLI sessions that received a preparation, 2 went on to judge. The `claudecode` plugin is excluded from this repository (`.git/info/exclude`) and ignores `cache_control`. Two differences are visible in the session files:

- A sampled preparation input starts with `[system]` and the judging input with `[user]`, so they share one leading character.
- The history grows inside a single user message. The plugin matches sessions per message (`findSession`), so a longer prefix appears to start a new child. This part is inferred from the code and the one-message sessions, not traced at run time.

The `claudecode` plugin addresses this by isolating leading system messages into `--system-prompt`, preserving the raw prefix in the prefilled child, and forwarding only the remainder (the review snapshot and judging instructions) on subsequent judging calls. The panel call preserves the child for the subsequent closing call (`panelCloseAsk`) to maintain its cache hits, and the final closing call terminates the child upon completion. Unclosed panel sessions from rounds without a closing call are evicted when the next council round begins. Diverged prefixes close the stale child, and incremental prefixes append. When two or more members share the same backend under the default configuration, they are evaluated in a single joint panel call, so the single prefilled child serves the full panel. The actual cache hit improvement from this fix has not yet been measured on a live backend.

Setting `MAGI_COUNCIL_PREFILL` to any value other than `auto` or `llama.cpp`, such as `off`, turns preparation off. Whether that lowers total token use has not been measured.

## Evaluating interim advice

The background worker keeps one unread finding for the next main request. A later review without advice leaves the finding and its original evidence boundary intact. Only a new validated finding replaces it. A new prompt, final deliberation or turn end invalidates pending advice.

Melchior checks assumptions against observations. Balthasar looks for counterexamples that pass existing checks. Casper looks for a reversible alternative before a costly decision. The model infers the stage from public plans and recent results. It skips planned checks and unfinished work alone. One finding quotes the goal or a public claim and a fresh result, describes the risk and gives a minimal check to distinguish the possibilities.

The store directory holds a separate `council-audit/<session ID>.jsonl` file. New directories and files use modes 0700 and 0600 respectively. Validated replies and the corresponding advice can contain sensitive quotes. Set `MAGI_COUNCIL_AUDIT=off` before startup to disable the separate audit file. Delivered system notes remain in the main session.

Join verdicts (`review`), discarded advice (`discard`), main request attempts (`request`) and replies (`response`) by `session` and `reviewThrough`. Retries can produce multiple attempts. Run `python3 bench/harbor/council_audit.py <trial-directory>` on a completed Harbor trial to compare advice with up to six subsequent tool starts, final decisions and score. Neither a reply nor subsequent tool use proves adoption.

Set `MAGI_REPLAY_INPUT` to a JSONL file with an anonymous id and journal path per single-task session. Set `MAGI_REPLAY_OUTPUT` to a new path and run `go test ./internal/app -run '^TestProgressReplayLocal$' -count=1`. This extracts distinct snapshots at 20, 40, 60 and 80 percent of foreground results before the first final review. Optionally set `MAGI_REPLAY_REPLIES` to a JSON file mapping `id/percent` to reply strings to validate quotes and format without calling models or running tools. Sampling times differ from live review intervals.

The main request includes the last reviewed event number and subsequent tool starts so the model can check whether newer evidence resolves the risk. The analyzer adds review time (`reviewMs`) and the wait from verdict to first request attempt (`queueMs`) to report `deliveryMs`. The field `additionalToolStarts` counts tool starts after the snapshot through request assembly.

Reviewers check the journal for counterevidence and subsequent fixes before raising a finding. They also check whether verification measures the requirement in the relevant initial state and environment. Prior advice stays outside subsequent reviews and final votes.

The offline report includes up to six tool starts before review, intervening starts through the main reply, up to six subsequent starts, failed CTRF checks and the turn end reason. Use `--labels <file>` to join a private JSON object keyed by `assessmentId`. Record `alreadyResolved`, `predictedFailure`, `changedApproach` and `extraWork` as true, false or null, with the evidence in `rationale`. Leave uncertain judgments null. Labels stay offline.
