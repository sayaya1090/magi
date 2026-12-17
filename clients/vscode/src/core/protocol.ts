/**
 * The daemon's wire, as the core spells it (`internal/adapter/daemon/protocol.go`).
 *
 * Field names are copied, not invented. TypeScript drops unknown keys silently and hands back
 * `undefined` for missing ones — the same trap Kotlin's `ignoreUnknownKeys` sets — so a name that
 * disagrees is not an exception but a default, and the screen says "nothing" while nothing fails.
 * `wire.test.ts` reads the Go source and checks these names against it.
 */

/**
 * The wire-protocol version this client speaks. The daemon carries its own in `about`. 2 since the
 * cutover to A2A: this client no longer sends hand or hand-state, which a daemon of 2 answers only with
 * a refusal (docs/proposals/a2a-companion-delegation-2026-12-08.md, D3).
 */
export const PROTO_VERSION = 2;

export interface Request {
  method: string;
  session?: string;
  text?: string;
  callId?: string;
  /** The permission verdict as the core spells it. One vocabulary, so the two cannot drift. */
  decision?: 'allow' | 'deny' | 'always';
  answer?: string;
  name?: string;
  keep?: boolean;
  tier?: 'project' | 'global';
  since?: number;
  /** Tool arguments, for the `tool` door — the ONE door that reads them. */
  args?: unknown;
  /**
   * `cron-set`: when the job comes round, in five cron fields.
   *
   * ⚠ **Top level, not inside `args`.** `answerCronEdit` reads `req.Schedule`, and this client sent
   * it as `args.schedule` — so the daemon got an empty schedule and nothing said so: Go's decoder
   * drops a field it does not know, and `args` is a field it knows and this door never reads. The
   * JetBrains client had it right; only this one was wrong.
   */
  schedule?: string;
  /**
   * `rewind`: how many TURNS to drop, not a sequence number.
   *
   * The door reads `n` and hands it to `App.Rewind(sid, n)`. `since` — which this client sent — is a
   * field the wire has (the transcript stream reads it) and this door never looks at, so the value
   * went nowhere and the daemon used its own default.
   */
  n?: number;
  /**
   * `hand`: whether the work handed over is a question rather than a request.
   *
   * The name is the core's (`Looking`, `json:"looking"`). The far side treats the two differently —
   * a question is answered without changing their workspace — so getting this wrong hands somebody
   * write access to their own tree when a person meant to ask them something.
   */
  looking?: boolean;
  /**
   * `submit`/`steer`: the files this prompt attaches, as `{path, lines}` (`WireRef`).
   *
   * Structured, not spliced into `text`. `internal/app/refs.go` renders each excerpt inside the
   * workspace jail, caps it, and persists it with the prompt — none of which happens for a path
   * written into the person's own words, which is what this client used to send.
   */
  refs?: { path: string; lines?: string }[];
}

/** One event out of the log, as `transcript` streams it. */
export interface Event {
  seq: number;
  type: string;
  ts?: string;
  actor?: { kind?: string; id?: string };
  data?: unknown;
}

export interface Waiting {
  args?: unknown;
  report?: unknown;
  /**
   * The call id an answer must carry.
   *
   * ⚠ The core spells it `id` (`Waiting.ID`, `json:"id"`). This declared it `callId` — the name the
   * REQUEST side uses — so anything reading it would have got `undefined` for ever, and the answer
   * built from it would have gone to nobody. Nothing read it yet, which is the only reason this
   * cost nothing; the JetBrains client has had `id` since it grew the type.
   */
  id?: string;
  /** "permission" | "question" — the core's own two words. */
  kind: string;
  what?: string;
  /** Why the policy stopped, for a permission; the grounds of a question. */
  reason?: string;
  /** The picks a question offers. */
  options?: string[];
  /** What approving would change — computed once in the app and carried, never recomputed here. */
  diff?: string;
}

export interface KnowledgeItem {
  importable?: boolean;
  name: string; kind: string; description: string; revision: string; managed: boolean;
  pinned: boolean; archived: boolean; cold: boolean; archive_candidate: boolean;
  protected: boolean; application_count: number; since: string; last_applied: string;
}

export interface SlotStatus {
  label: string;
  variant?: 'info' | 'warning' | 'success' | 'error';
  badge?: number;
}

export interface SlotItem {
  id: string;
  label: string;
  value: string;
  description?: string;
  warning?: boolean;
}

export interface SlotAction {
  id: string;
  label: string;
  description?: string;
  variant?: 'primary' | 'secondary' | 'ghost';
}

export interface PluginSlot {
  id: string;
  plugin: string;
  target: string;
  title: string;
  description?: string;
  status?: SlotStatus;
  items?: SlotItem[];
  actions?: SlotAction[];
}

export interface Response {
  theme?: {dark?: Record<string,string>; light?: Record<string,string>};
  knowledge?: KnowledgeItem[];
  slots?: PluginSlot[];
  /** `commands` only: the plugin slash commands a composer may run instead of saying the line. */
  commands?: { name: string; description?: string }[];
  ok: boolean;
  error?: string;
  out?: string;
  commandNoted?: boolean;
  /**
   * The tool names a roster carries — `tools`, and also `mcp-attach`, which answers with what the
   * server it just attached offers (`answerMCPAttach` returns `Response{OK: true, Tools: names}`).
   *
   * Undeclared until now, so the attach answer's most useful half could not be read at all: the
   * screen could say "attached" and never what was attached. The JetBrains client has read this
   * field since it grew the same button.
   */
  /** `status`: what to call the person, when a plugin renamed them (`magi.set_user_label`). */
  user?: string;
  /**
   * `status`: whether this companion ends a working turn by declaring to a council.
   *
   * A runtime fact, settable per companion, and it sits in the same answer as `permission` and
   * `model` — the three things "what is this companion running on" is made of. This client read
   * two of the three. The core put it on the wire because something outside the daemon has to be
   * able to tell the truth about it: the gap it closes was measured when a helper's tool
   * descriptions told a model to finish with `council{complete:true}` on a companion that had the
   * council switched off, and the model called it and got `unknown tool: council`.
   */
  council?: boolean;
  tools?: string[];
  /** `about` only: the daemon's wire version and what it will answer. */
  proto?: number;
  caps?: string[];
  version?: string;
  /**
   * `about`: which PROCESS is answering — fresh per process, never inherited.
   *
   * It is how a window tells the daemon it started from one that replaced it. A PID cannot: an
   * update re-executes the daemon, so the number stops matching something that is still the same
   * companion, and a dead daemon's number can be handed to a stranger. Both look identical to a
   * client holding a number, and the core carries this so they need not (see `InstanceID` in
   * `internal/adapter/daemon/instance.go`, docs/CLIENT_LIFECYCLE §4).
   *
   * ⚠ **Absent means "cannot tell", never "not a match."** A daemon older than the field sends
   * nothing, and reading that as a mismatch would make every window decide its own companion is a
   * stranger.
   *
   * Tracking, not authority: knowing it permits nothing.
   */
  instance?: string;
  /**
   * `about`: the owning LINEAGE — this window's daemon and every successor that replaced it.
   *
   * Inherited across a self-update, unlike `instance`, and that difference is the point: a
   * daemon answering with the same owner and a new instance updated itself; one answering with a
   * different owner is somebody else's.
   *
   * ⚠ **Absent means nobody owns it** — a daemon started from a terminal — which is a different
   * fact from "owned by someone I cannot see". A window must not adopt a daemon it did not start,
   * and must not kill one either.
   *
   * Tracking, not authority: lifetime control travels only along the pipe the owner holds.
   */
  owner?: string;
  /** `status`: absent when the engine is not blocked on anybody. */
  waiting?: Waiting;
  /** `status`: the latest progress note from a tool still running. Empty most of the time. */
  doing?: string;
  /** `status`: the counted figures behind `doing` (a compaction's parts, characters, elapsed), when there are any. */
  progress?: Progress;
  /**
   * `status`: how this companion is set up right now.
   *
   * The daemon has always sent these (`answerStatus` fills Permission, Backend and — when the
   * request names a session — Model). Nothing here read them, so every screen had to say "ask
   * elsewhere" about the one question a person opens the panel with: what is answering me.
   *
   * ⚠ `model` is only filled when the request carries a session. A poll that asks `status` with no
   * session gets a reply with no model, and reading that absence as "no model" would be wrong: it
   * means nobody said which conversation.
   */
  permission?: string;
  backend?: string;
  /** Saved provider selected for this session; absent for the default backend. */
  profile?: string;
  model?: string;
  /** `transcript`: one frame per event. */
  event?: Event;
  /** A stream's opening note — e.g. that a tail was asked for and a whole conversation is coming. */
  why?: string;
  /**
   * `transcript`: **the replay ends here** — what follows is happening as it happens.
   *
   * Arrives on a frame with no event, which is what this stream already uses to talk about itself
   * (`why` does). Before it existed a reader could not tell "still catching up" from "caught up and
   * nothing is happening", and the place that hurts is an EMPTY conversation: a panel with no rows
   * looks identical whether the replay has not arrived or nothing was ever said in it.
   */
  live?: boolean;
  /**
   * A stream is **finished** — no further frame is coming and the connection is about to close.
   * `live`'s sibling, for the other end of the same problem.
   *
   * ⚠ **The closing of a socket is not reliable news on Windows.** AF_UNIX there loses a close that
   * follows a write too closely: measured with no magi code involved, 12 of 600 rounds (2026-09-13;
   * the core's `Response.Over` carries the whole table). The data arrives and the end-of-file does
   * not, so a reader that waits for the socket waits for ever. A deadline is no defence — a quiet
   * transcript stream is normal, so silence and a lost close look the same.
   *
   * Arrives on a frame with no event, like `live` and `why`, so a reader that ignores it behaves
   * exactly as it did before: it goes back to waiting for the close.
   */
  over?: boolean;
  session?: string;
  /**
   * `sessions` / `children`: one conversation, as `daemon.SessionRow` spells it.
   *
   * Typed rather than `unknown[]` for the reason `handover` was: an untyped wire lets each reader
   * cast it to a shape of its own, and a name that is not on the wire then reads as `undefined`
   * with nothing failing. That cost two measured defects in one session — a handover that died
   * read as "working" for the life of the window, and a fleet row from another machine drew like
   * one this window could talk to. Typed, an invented name stops compiling.
   */
  sessions?: SessionRow[];
  /** `prompts`: what a person typed to this workspace, every conversation, newest first, each once. */
  prompts?: { text?: string; at?: string; session?: string }[];
  /** `profiles`: the backends this daemon's config names. */
  profiles?: { name?: string; tier?: string }[];
  /** `config-get`: the settings it will let a client change — a whitelist held by the engine. */
  config?: {
    key?: string; value?: string; source?: string; tier?: string; file?: string;
    applies?: string; doc?: string; profile?: boolean;
    /**
     * A config layer that would not PARSE, and the reason — a string, not a flag.
     *
     * ⚠ Declared `boolean` here until 2026-09-10, which is a shape the daemon never sends and which
     * could not have carried the reason even if something had drawn it. The core says what the
     * silence costs: "A file with a typo in it and a file that says nothing are the same absence to
     * a reader who is only shown values… A read that cannot say 'your global file is broken' is the
     * third silence."
     */
    unreadable?: string;
  }[];
  /** `roster`: the companions this machine can name. */
  roster?: RosterRow[];
  /** `hand-state`: how the work handed to another companion is going. */
  /**
   * `hand-state`: what became of one piece of work handed to a companion.
   *
   * Two endings, and they are not the same one — the core says so and says what collapsing them
   * costs: `done` means a turn finished and `answer` is what was said; `over` means nothing is
   * coming and `news` says why. "A caller that collapsed them would report a crash as an empty
   * answer."
   *
   * It was `unknown` here, so the reader cast it to a shape of its own — and got two of the four
   * names wrong. Typed now: an invented name stops compiling instead of reading `undefined`.
   */
  handover?: { done?: boolean; answer?: string; news?: string; over?: boolean };
  /**
   * The doors that answer a STRUCT rather than prose.
   *
   * ⚠ None of these fills `out`, measured against a live daemon. The panel read `out` for all of
   * them and drew nothing, on every build, without failing — an absent field is an empty string and
   * an empty string parses to an empty list.
   */
  jobs?: {
    taskAutoApproval?: boolean;
    approvals?: { session: string; requester: string; prompt: Waiting }[];
    outgoing?: { receipt: string; to: string; request: string; started: string }[];
    background?: { id?: string; command?: string; running?: boolean; killed?: boolean;
      exit?: number; started?: string; tail?: string }[];
    children?: { id?: string; tool?: string; task?: string; started?: string; ended?: string;
      running?: boolean; steps?: number; err?: string }[];
    queued?: { kind?: string; text?: string; from?: string }[];
  };
  cron?: {
    name?: string; schedule?: string; enabled?: boolean; next?: string; problem?: string;
    command?: string; timeout?: string; prompt?: string;
  }[];
  context?: {
    model?: string; window?: number; used?: number; promptIn?: number; estimated?: boolean; messages?: number;
    cached?: number; cacheReported?: boolean; compactions?: number; shed?: number;
    lastAt?: string; lastBefore?: number; lastAfter?: number;
    /**
     * The last fold's shards — the subjects whose full detail is still in the log.
     *
     * ⚠ Typed `unknown` here until 2026-09-10, which reads like caution and behaves like the wrong
     * type: nothing can iterate it, so nothing did. The core says what the silence costs — these
     * are "what 'the detail is not lost' means concretely, and **naming them is the difference
     * between that claim and a promise**". A panel that says "folded 3×" and nothing else has made
     * the promise without the naming.
     */
    topics?: string[];
    parts?: Record<string, number>;
  };
  /**
   * `children`: the conversations this one spawned.
   *
   * ⚠ Its OWN field, not `sessions`. Reading `sessions` here returns nothing for ever — measured
   * 2026-09-09 by listing what each door fills, and this client did exactly that.
   */
  children?: SessionRow[];
  /**
   * `complete`: why the answer was empty, when it was.
   *
   * The door answers ok with nothing rather than failing — a completer with nothing to say is the
   * ordinary case. So the only way to tell "switched off" from "the model had nothing" is this
   * field, and dropping it makes "why is completion silent" unanswerable.
   *
   * ⚠ `suggest` does NOT fill it, though this said it did until 2026-09-10. `answerSuggest` returns
   * `Response{OK: true, Out: out}` and nothing else; measured against a running daemon, an empty
   * suggestion comes back as bare `{"ok":true}`. So for the composer's hint the only fact on the
   * wire is `error` — a refusal — and silence with `ok` means exactly nothing was said.
   */
  reason?: string;
  /** `job-kill` / `mcp-detach`: whether anything was actually removed. */
  removed?: boolean;
  models?: string[];
  /**
   * `recovery-state` / `resolve-call` / `recovery-retry`: what the last stop left in this conversation.
   * `kind` is none, resumable, needs_check or recovery_failed. Resolve and retry answer with the state
   * re-read after the write, so the strip is redrawn from the daemon and not from a guess.
   */
  recovery?: {
    kind?: string; messageId?: string; at?: string; reason?: string;
    uncertain?: { callId?: string; tool?: string; target?: string; verdict?: string }[];
  };
  /**
   * ⚠ There was a `done?: boolean` here until 2026-09-10, and no door has ever filled one. `Done`
   * is a field of `Handover` — which this file declares separately and which `handoff.ts` reads
   * correctly — so the top-level name was a second, empty copy of a real fact, sitting where a
   * reader would find it first.
   */
}

/** A door this build advertises in `about`. Read the advertisement; never call an absent door. */
export type Cap =
  | 'handshake' | 'roster' | 'transcript' | 'sessions' | 'session-new' | 'children'
  | 'cron' | 'cron-set' | 'cron-remove' | 'job-kill' | 'tool-servers' | 'settings' | 'context' | 'recovery';

/** One conversation on the roster or the session list (`daemon.SessionRow`). */
export interface SessionRow {
  id?: string;
  title?: string;
  agent?: string;
  origin?: string;
  model?: string;
  labels?: string[];
  for?: string;
  created?: string;
  lastActivity?: string;
}

/**
 * One companion on this machine, or one another machine told us about (`daemon.RosterRow`).
 *
 * ⚠ `live` and `sighting` are the pair that says whether this window can DIAL the row, and both
 * are `omitempty`: a false `live` is never sent, so `live === false` cannot happen and a branch
 * written on it never runs. Presence is the whole signal.
 */
export interface RosterRow {
  host?: string;
  socket?: string;
  name?: string;
  role?: string;
  team?: string;
  hub?: boolean;
  workdir?: string;
  account?: string;
  state?: string;
  version?: string;
  pid?: number;
  addr?: string;
  started?: string;
  by?: string;
  /**
   * ⚠ **These five drifted out of step with the struct.** Measured against `RosterRow`
   * (`internal/adapter/daemon/roster.go`) 2026-09-10: `hub` was `string` for a bool, `can` was
   * `string[]` for an int, `does` was `string` for a `[]string`, `waiting` was `string` for an int,
   * `handling` was `number` for a bool.
   *
   * A wrong type here is not cosmetic and TypeScript cannot catch it — JSON crosses the boundary as
   * `unknown` and this declaration is a promise nobody checks. What it DOES do is block the correct
   * read: `r.waiting > 0` was rejected with "Operator '>' cannot be applied to types 'string' and
   * 'number'", so the one screen that wants the queue depth could not compile it.
   *
   * `can` is a COUNT of what a companion can take, not a list; `does` is the list.
   */
  can?: number;
  does?: string[];
  waiting?: number;
  /**
   * In the middle of a piece of handed-over work when last seen.
   *
   * Not a spare fact: the core signs it beside `waiting` because together they decide routing —
   * "fleet.Resolve routes a team address to the lightest companion, and **load is Waiting + (1 if
   * Handling)**". A row that shows only the queue calls a companion free when it is carrying one.
   */
  handling?: boolean;
  session?: string;
  permission?: string;
  backend?: string;
  model?: string;
  user?: string;
  live?: boolean;
  sighting?: boolean;
  ageSeconds?: number;
}

/**
 * Counted, never estimated (core `event.Progress`). `total` 0 means the number of parts is unknown,
 * and a bar must not invent a share then.
 */
export interface Progress {
  done: number;
  total: number;
  chars: number;
  elapsedMs: number;
}
