import * as crypto from 'crypto';
import * as fs from 'fs';
import * as https from 'https';
import * as path from 'path';
import type { TLSSocket } from 'tls';

/**
 * Handing work over through a companion's A2A endpoint (stage 3 of
 * docs/proposals/a2a-companion-delegation-2026-12-08.md, behind MAGI_A2A until the cutover).
 *
 * The editor hands work only to companions on this machine (`peers` drops sightings), so the one door
 * it needs is the loopback door every daemon of this account shares. It is reached over HTTPS with
 * this machine's own identity as the client certificate, and the door's key — this machine's key too
 * (D2) — pinned by fingerprint.
 *
 * Nothing here touches `vscode`, so the node test runner and the Electron runtime can both load it.
 */

/** The flag, read the way the core reads it (`cmd/magi/a2adoor.go` a2aOn). */
export function a2aOn(env: NodeJS.ProcessEnv = process.env): boolean {
  return ['1', 'true', 'on', 'yes'].includes((env.MAGI_A2A ?? '').trim().toLowerCase());
}

/** Values copied from `internal/adapter/a2a/wire.go` — one spelling each, on both sides. */
export const A2A_VERSION = '1.0';
export const LOOKING_EXTENSION = 'https://github.com/sayaya1090/magi/a2a/ext/looking/v1';
export const LABEL_KEY = 'magiLabel';

/**
 * The TLS 1.3 signature algorithms this client offers.
 *
 * ⚠ **`ed25519` must be named, in lower case.** The Electron inside VS Code links BoringSSL, whose
 * default ClientHello does not offer ed25519 — and every magi key is ed25519, so with the defaults
 * the handshake fails on the SERVER's certificate before any client certificate is looked at
 * (proposal §5.3 (a): "peer doesn't support any of the certificate's signature algorithms").
 * `Ed25519` is refused by BoringSSL as an invalid algorithm name. The other two keep the list a list
 * for runtimes that would otherwise have offered them.
 */
export const SIGALGS = 'ed25519:ecdsa_secp256r1_sha256:rsa_pss_rsae_sha256';

/** The fingerprint of a certificate's public key, in the core's form (`identity.FingerprintOf`). */
export function fingerprintOf(cert: crypto.X509Certificate | Buffer | string): string {
  const x = cert instanceof crypto.X509Certificate ? cert : new crypto.X509Certificate(cert);
  const spki = x.publicKey.export({ type: 'spki', format: 'der' });
  return 'SHA256:' + crypto.createHash('sha256').update(spki).digest('base64').replace(/=+$/, '');
}

/** This machine's identity: the files `identity.Load` writes under the config directory. */
export interface Identity { cert: string; key: string; fingerprint: string }

export function loadIdentity(configDir: string): Identity | null {
  try {
    const cert = fs.readFileSync(path.join(configDir, 'fleet-cert.pem'), 'utf8');
    const key = fs.readFileSync(path.join(configDir, 'fleet-key.pem'), 'utf8'); // PKCS#8
    return { cert, key, fingerprint: fingerprintOf(cert) };
  } catch {
    return null;
  }
}

/**
 * Where a companion on this machine answers A2A, or null.
 *
 * Its record first (`<socket>.session`, field `a2a` — the URL the daemon advertises), and failing that
 * the loopback door's address file. Null is "no endpoint": the caller hands work over the older way.
 */
export function endpointOf(socket: string, configDir: string): string | null {
  try {
    const rec = JSON.parse(fs.readFileSync(socket + '.session', 'utf8')) as { a2a?: unknown };
    if (typeof rec.a2a === 'string' && rec.a2a.startsWith('https://')) return rec.a2a;
  } catch { /* no record, or an unreadable one: try the address file */ }
  try {
    const addr = fs.readFileSync(path.join(configDir, 'fleet-listen.addr'), 'utf8').trim();
    if (addr) return `https://${addr}/a2a/${path.basename(socket).replace(/\.sock$/, '')}`;
  } catch { /* no door on this machine */ }
  return null;
}

/** A JSON-RPC error as the door sends it (spec 9.5). */
export interface RpcError { code: number; message: string; data?: { reason?: string; domain?: string }[] }

/** A failure from the door: a JSON-RPC error, or the HTTP status of a door with no /a2a. */
export class A2AError extends Error {
  constructor(readonly rpc: RpcError | null, readonly status: number, message: string) { super(message); }
  get reason(): string { return this.rpc?.data?.find((d) => d?.reason)?.reason ?? ''; }
}

export type TaskState = string;
export interface Part { text?: string }
export interface Task {
  id: string;
  status: { state: TaskState; message?: { parts?: Part[] } };
  artifacts?: { name?: string; parts?: Part[] }[];
}
export interface StreamResponse {
  task?: Task;
  statusUpdate?: { taskId: string; status: Task['status'] };
  artifactUpdate?: { taskId: string; artifact: { name?: string; parts?: Part[] } };
}

const TERMINAL = new Set(['TASK_STATE_COMPLETED', 'TASK_STATE_FAILED', 'TASK_STATE_CANCELED', 'TASK_STATE_REJECTED']);

const text = (parts?: Part[]): string => (parts ?? []).map((p) => p.text ?? '').filter(Boolean).join('\n');

/**
 * What has been heard about one task, folded from the events of its streams — the inverse of the
 * core's TaskOf/Follow, and the same shape `hand-state` carried, so one reader draws both wires.
 */
export class Seen {
  id = '';
  state: TaskState = '';
  news = '';
  answer = '';

  task(t: Task): void {
    this.id = t.id;
    this.status(t.status);
    for (const a of t.artifacts ?? []) this.artifact(a);
  }

  event(ev: StreamResponse): void {
    if (ev.task) this.task(ev.task);
    else if (ev.artifactUpdate) this.artifact(ev.artifactUpdate.artifact);
    else if (ev.statusUpdate) this.status(ev.statusUpdate.status);
  }

  private status(s: Task['status']): void {
    this.state = s?.state ?? '';
    this.news = text(s?.message?.parts);
  }

  private artifact(a: { name?: string; parts?: Part[] }): void {
    if (a?.name === 'answer') this.answer = text(a.parts);
  }

  get ended(): boolean { return TERMINAL.has(this.state); }

  /** The `handover` this stands for, for `handState` to read. */
  handover(): { done?: boolean; answer?: string; news?: string; over?: boolean } {
    if (this.state === 'TASK_STATE_COMPLETED') return { done: true, answer: this.answer };
    if (this.state === 'TASK_STATE_CANCELED') {
      return { over: true, news: this.news || 'it was taken off their queue before it started' };
    }
    if (TERMINAL.has(this.state)) return { over: true, news: this.news };
    return this.news ? { news: this.news } : {};
  }
}

/**
 * The sentence a person reads for a door's error, and whether it ends the wait for good.
 *
 * D4/D5 from the new side (§5.2): a refusal is the companion's own sentence, untouched; a door with no
 * /a2a, a door that calls this client's method old, and a door in front of a companion that has not
 * restarted each say which side is behind and what to do — and none of them is retried. Anything
 * else (a dropped link) is not final, and says so by returning null.
 */
export function explain(err: unknown, who: string): string | null {
  if (!(err instanceof A2AError)) return null;
  if (err.status === 404) {
    return `${who}'s door has no /a2a path: its magi is older than A2A (or was started without MAGI_A2A). ` +
      'Upgrade magi there — this was not retried.';
  }
  switch (err.reason) {
    case 'MAGI_COMPANION_REFUSED': return err.rpc?.message ?? 'refused';
    case 'MAGI_UPGRADE_REQUIRED':
      return `${who} and this editor's magi do not hand work to each other (${err.rpc?.message}). ` +
        'Upgrade magi so both are the same version — this was not retried.';
    case 'MAGI_RESTART_REQUIRED':
      return `${who} is running a magi older than the door in front of it, and cannot take work this way ` +
        `until it is restarted. Restart ${who} — this was not retried.`;
  }
  return null;
}

let ids = 0;

/**
 * One companion's endpoint, reached with this machine's identity and the door pinned to `pin`.
 *
 * A request is written only after the door's key has been checked. Node does not call
 * `checkServerIdentity` for a certificate it has already found unverifiable, and a self-signed one
 * always is, so the pin is checked by hand on `secureConnect` — before the body (which holds the
 * work) leaves this process.
 */
export class A2AClient {
  constructor(readonly url: string, private readonly id: Identity, private readonly pin: string = id.fingerprint) {}

  /** One call: the open response once the door is known to be the right one. */
  private post(method: string, params: unknown, signal?: AbortSignal): Promise<{ status: number; type: string; body: NodeJS.ReadableStream }> {
    const body = JSON.stringify({ jsonrpc: '2.0', id: ++ids, method, params });
    const u = new URL(this.url);
    return new Promise((resolve, reject) => {
      const req = https.request({
        host: u.hostname, port: u.port, path: u.pathname, method: 'POST',
        cert: this.id.cert, key: this.id.key,
        minVersion: 'TLSv1.3', sigalgs: SIGALGS,
        rejectUnauthorized: false, // pinned below, by fingerprint
        agent: false,              // a fresh connection, so every one is pinned before it carries anything
        signal,
        headers: {
          'Content-Type': 'application/json',
          'Accept': 'text/event-stream, application/json',
          'A2A-Version': A2A_VERSION,
          'A2A-Extensions': LOOKING_EXTENSION,
          'Content-Length': Buffer.byteLength(body),
        },
      }, (res) => {
        resolve({ status: res.statusCode ?? 0, type: String(res.headers['content-type'] ?? ''), body: res });
      });
      req.on('error', reject);
      req.on('socket', (s) => {
        const sock = s as TLSSocket;
        sock.once('secureConnect', () => {
          const raw = sock.getPeerCertificate(false)?.raw;
          const got = raw ? fingerprintOf(raw) : '';
          if (got !== this.pin) {
            req.destroy(new Error(`the door at ${this.url} is ${got || 'nobody'}, not ${this.pin}`));
            return;
          }
          req.end(body);
        });
      });
    });
  }

  /** Send, and read a one-shot answer — or throw the error the door answered with. */
  private async once(method: string, params: unknown): Promise<unknown> {
    const r = await this.post(method, params);
    const all = await readAll(r.body);
    if (r.status === 404) throw new A2AError(null, 404, `${method}: HTTP 404`);
    let msg: { result?: unknown; error?: RpcError };
    try { msg = JSON.parse(all); } catch { throw new A2AError(null, r.status, `${method}: not JSON-RPC (HTTP ${r.status})`); }
    if (msg.error) throw new A2AError(msg.error, r.status, `${method}: ${msg.error.code} ${msg.error.message}`);
    return msg.result;
  }

  /** Open a stream: SendStreamingMessage or SubscribeToTask. Each event is handed to `each`. */
  private async stream(method: string, params: unknown, each: (ev: StreamResponse) => void, signal?: AbortSignal): Promise<void> {
    const r = await this.post(method, params, signal);
    if (r.status === 404) { await readAll(r.body); throw new A2AError(null, 404, `${method}: HTTP 404`); }
    if (!r.type.startsWith('text/event-stream')) {
      const all = await readAll(r.body);
      let msg: { result?: unknown; error?: RpcError } = {};
      try { msg = JSON.parse(all); } catch { /* fall through */ }
      if (msg.error) throw new A2AError(msg.error, r.status, `${method}: ${msg.error.code} ${msg.error.message}`);
      throw new A2AError(null, r.status, `${method}: no stream (HTTP ${r.status})`);
    }
    await readEvents(r.body, (data) => {
      const msg = JSON.parse(data) as { result?: StreamResponse; error?: RpcError };
      if (msg.error) throw new A2AError(msg.error, r.status, `${method}: ${msg.error.code} ${msg.error.message}`);
      if (msg.result) each(msg.result);
    });
  }

  /** Hand work over and follow it: one call, the first event is the task. */
  send(textIn: string, label: string, looking: boolean, each: (ev: StreamResponse) => void, signal?: AbortSignal): Promise<void> {
    return this.stream('SendStreamingMessage', {
      message: {
        messageId: `vscode-${Date.now()}-${++ids}`,
        role: 'ROLE_USER',
        parts: [{ text: textIn }],
        metadata: { [LOOKING_EXTENSION]: { looking }, [LABEL_KEY]: label },
        extensions: [LOOKING_EXTENSION],
      },
    }, each, signal);
  }

  /** Pick a stream back up. Its first event is the task as it stands. */
  subscribe(id: string, each: (ev: StreamResponse) => void, signal?: AbortSignal): Promise<void> {
    return this.stream('SubscribeToTask', { id }, each, signal);
  }

  /** The task as it stands — for work that ended, which cannot be subscribed to. */
  async get(id: string): Promise<Task> {
    return (await this.once('GetTask', { id })) as Task;
  }

  /** The list call, for a connection check that hands nothing over. */
  async list(): Promise<unknown> {
    return this.once('ListTasks', {});
  }
}

function readAll(body: NodeJS.ReadableStream): Promise<string> {
  return new Promise((resolve, reject) => {
    let s = '';
    body.setEncoding('utf8');
    body.on('data', (c: string) => { s += c; });
    body.on('end', () => resolve(s));
    body.on('error', reject);
  });
}

/** Read SSE events as they arrive: `data:` lines, an empty line ending each (spec 9.4.2). */
export function readEvents(body: NodeJS.ReadableStream, each: (data: string) => void): Promise<void> {
  return new Promise((resolve, reject) => {
    let buf = '';
    let data: string[] = [];
    let failed = false;
    body.setEncoding('utf8');
    body.on('data', (chunk: string) => {
      if (failed) return;
      buf += chunk;
      let nl: number;
      while ((nl = buf.indexOf('\n')) >= 0) {
        const line = buf.slice(0, nl).replace(/\r$/, '');
        buf = buf.slice(nl + 1);
        if (line === '') {
          if (data.length) {
            const ev = data.join('\n');
            data = [];
            try { each(ev); } catch (e) { failed = true; reject(e); return; }
          }
        } else if (line.startsWith('data:')) {
          data.push(line.slice(5).replace(/^ /, ''));
        }
      }
    });
    body.on('end', () => { if (!failed) resolve(); });
    body.on('close', () => { if (!failed) resolve(); });
    body.on('error', (e) => { if (!failed) reject(e); });
  });
}

/** How a dropped stream is picked back up: at once, then backing off as the older wire did. */
export const RETRY_FIRST_MS = 5_000;
export const RETRY_SLOWEST_MS = 120_000;

/**
 * Follow one task to its end: read the stream, pick it back up when it drops (SubscribeToTask), read
 * work that ended in between with GetTask, and stop on an ending or on `signal`.
 *
 * `heard` is called with the fold after every event; `final` once, with the closing sentence when
 * the wait ended without the task saying so (the companion forgot it, or a door became too old).
 */
export async function follow(
  cl: A2AClient, seen: Seen, who: string, heard: () => void,
  signal: AbortSignal, first?: Promise<void>, sleep = (ms: number) => new Promise((r) => setTimeout(r, ms)),
): Promise<string | null> {
  let wait = 0;
  let current = first;
  while (!signal.aborted) {
    if (current) {
      try { await current; } catch { /* a dropped link: picked back up below */ }
      current = undefined;
      if (seen.ended || signal.aborted) return null;
    }
    await sleep(wait);
    wait = Math.min(Math.max(wait * 2, RETRY_FIRST_MS), RETRY_SLOWEST_MS);
    if (signal.aborted) return null;
    try {
      current = cl.subscribe(seen.id, (ev) => { seen.event(ev); heard(); wait = 0; }, signal);
      // Let the subscription's own refusal (an error before any event) be read here.
      await current;
      current = undefined;
      if (seen.ended) return null;
    } catch (e) {
      current = undefined;
      if (!(e instanceof A2AError)) continue;
      if (e.reason === 'UNSUPPORTED_OPERATION') {
        // Ended while nobody was subscribed: GetTask says how.
        try { seen.task(await cl.get(seen.id)); heard(); } catch { continue; }
        if (seen.ended) return null;
        continue;
      }
      if (e.reason === 'TASK_NOT_FOUND') {
        return `${who} has no record of this request any more — it restarted, and what it was doing was not finished.`;
      }
      const s = explain(e, who);
      if (s) return s;
    }
  }
  return null;
}
