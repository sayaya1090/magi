import { test } from 'node:test';
import * as assert from 'node:assert/strict';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import { PassThrough } from 'stream';
import {
  A2AClient, A2AError, SIGALGS, Seen, StreamResponse, Task, a2aOn, endpointOf, explain, follow, readEvents,
} from '../core/a2a';
import { handState } from '../core/handoff';
import { Response } from '../core/protocol';

/** Stage 3: the editor's A2A client. The connection itself is tested against a real door from Go. */

test('the flag reads like the core reads it, and is off by default', () => {
  assert.equal(a2aOn({}), false);
  assert.equal(a2aOn({ MAGI_A2A: '' }), false);
  assert.equal(a2aOn({ MAGI_A2A: '0' }), false);
  for (const on of ['1', 'true', 'ON', 'yes']) assert.equal(a2aOn({ MAGI_A2A: on }), true, on);
});

/** ★ §5.3 (a): BoringSSL fails without ed25519 offered, and refuses the capitalised spelling. */
test('ed25519 is offered, spelled in lower case', () => {
  assert.ok(SIGALGS.split(':').includes('ed25519'));
  assert.ok(!SIGALGS.includes('Ed25519'));
});

test('the endpoint is the record’s a2a URL first, then the loopback door’s address file', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'a2a-'));
  const sock = path.join(dir, 'daemon-design-abc.sock');
  assert.equal(endpointOf(sock, dir), null, 'no record and no door: the older way');
  fs.writeFileSync(path.join(dir, 'fleet-listen.addr'), '127.0.0.1:4321\n');
  assert.equal(endpointOf(sock, dir), 'https://127.0.0.1:4321/a2a/daemon-design-abc');
  fs.writeFileSync(sock + '.session', JSON.stringify({ session: 's', a2a: 'https://127.0.0.1:9/a2a/daemon-design-abc' }));
  assert.equal(endpointOf(sock, dir), 'https://127.0.0.1:9/a2a/daemon-design-abc');
});

test('SSE events are read however the bytes are split', async () => {
  const body = new PassThrough();
  const got: string[] = [];
  const done = readEvents(body, (d) => got.push(d));
  body.write('data: {"a"');
  body.write(':1}\n\n: comment\ndata: {"b":2}\r\n');
  body.end('\n');
  await done;
  assert.deepEqual(got, ['{"a":1}', '{"b":2}']);
});

const task = (state: string, news = '', answer?: string): Task => ({
  id: 't1',
  status: { state, message: news ? { parts: [{ text: news }] } : undefined },
  artifacts: answer === undefined ? undefined : [{ name: 'answer', parts: [{ text: answer }] }],
});

/** The fold reads into the same `handover` shape `hand-state` carried, so one reader draws both wires. */
test('what a stream says folds into the handover the panel already draws', () => {
  const s = new Seen();
  s.task(task('TASK_STATE_SUBMITTED', 'not started yet — 1 of 1 waiting'));
  assert.equal(s.id, 't1');
  assert.deepEqual(handState({ ok: true, handover: s.handover() } as Response), { line: 'working', over: false });
  s.event({ artifactUpdate: { taskId: 't1', artifact: { name: 'answer', parts: [{ text: 'done it\nmore' }] } } });
  s.event({ statusUpdate: { taskId: 't1', status: { state: 'TASK_STATE_COMPLETED' } } });
  assert.ok(s.ended);
  assert.deepEqual(handState({ ok: true, handover: s.handover() } as Response), { line: 'done: done it', over: true });

  const f = new Seen();
  f.task(task('TASK_STATE_FAILED', 'design is no longer running'));
  assert.deepEqual(handState({ ok: true, handover: f.handover() } as Response),
    { line: 'stopped: design is no longer running', over: true });
});

const rpc = (code: number, reason: string, message: string, status = 200): A2AError =>
  new A2AError({ code, message, data: [{ reason, domain: 'magi' }] }, status, message);

/** ★ D5: a refusal is the companion's own sentence. D4: the old-side errors say what to do, once. */
test('door errors read as the sentences §5.2 promises', () => {
  assert.equal(explain(rpc(-32004, 'MAGI_COMPANION_REFUSED', 'design has 8 waiting already'), 'design'),
    'design has 8 waiting already');
  assert.match(explain(new A2AError(null, 404, 'HTTP 404'), 'design') ?? '', /no \/a2a path.*Upgrade magi.*not retried/);
  assert.match(explain(rpc(-32603, 'MAGI_RESTART_REQUIRED', 'x'), 'design') ?? '', /Restart design — this was not retried/);
  assert.match(explain(rpc(-32601, 'MAGI_UPGRADE_REQUIRED', 'x'), 'design') ?? '', /Upgrade magi.*not retried/);
  assert.equal(explain(new Error('ECONNRESET'), 'design'), null, 'a dropped link is not final');
});

/** A client whose calls are scripted: what `follow` does with each answer the door can give. */
class Scripted {
  subscribes = 0;
  gets = 0;
  constructor(private readonly onSubscribe: (n: number, each: (ev: StreamResponse) => void) => Promise<void>,
              private readonly onGet: () => Promise<Task> = async () => task('TASK_STATE_WORKING')) {}
  subscribe(_id: string, each: (ev: StreamResponse) => void): Promise<void> {
    return this.onSubscribe(++this.subscribes, each);
  }
  get(): Promise<Task> { this.gets++; return this.onGet(); }
}

const noSleep = async (): Promise<void> => undefined;

test('a dropped stream is picked back up, and its first event is the task as it stands', async () => {
  const s = new Seen();
  s.task(task('TASK_STATE_WORKING'));
  const cl = new Scripted(async (_n, each) => {
    each({ task: task('TASK_STATE_WORKING') });
    each({ artifactUpdate: { taskId: 't1', artifact: { name: 'answer', parts: [{ text: 'green' }] } } });
    each({ statusUpdate: { taskId: 't1', status: { state: 'TASK_STATE_COMPLETED' } } });
  });
  const closing = await follow(cl as unknown as A2AClient, s, 'design', () => undefined,
    new AbortController().signal, Promise.reject(new Error('ECONNRESET')), noSleep);
  assert.equal(closing, null);
  assert.equal(cl.subscribes, 1);
  assert.deepEqual(s.handover(), { done: true, answer: 'green' });
});

test('work that ended while nobody was subscribed is read with GetTask', async () => {
  const s = new Seen();
  s.task(task('TASK_STATE_WORKING'));
  const cl = new Scripted(async () => { throw rpc(-32004, 'UNSUPPORTED_OPERATION', 'ended'); },
    async () => task('TASK_STATE_COMPLETED', '', 'chart drawn'));
  const closing = await follow(cl as unknown as A2AClient, s, 'design', () => undefined,
    new AbortController().signal, Promise.resolve(), noSleep);
  assert.equal(closing, null);
  assert.equal(cl.gets, 1);
  assert.deepEqual(s.handover(), { done: true, answer: 'chart drawn' });
});

test('a companion that forgot the task ends the wait, and a restart notice is not retried', async () => {
  const s = new Seen();
  s.task(task('TASK_STATE_WORKING'));
  const gone = new Scripted(async () => { throw rpc(-32001, 'TASK_NOT_FOUND', 'no task'); });
  assert.match(await follow(gone as unknown as A2AClient, s, 'design', () => undefined,
    new AbortController().signal, Promise.resolve(), noSleep) ?? '', /restarted/);
  assert.equal(gone.subscribes, 1);

  const old = new Scripted(async () => { throw rpc(-32603, 'MAGI_RESTART_REQUIRED', 'x'); });
  assert.match(await follow(old as unknown as A2AClient, s, 'design', () => undefined,
    new AbortController().signal, Promise.resolve(), noSleep) ?? '', /Restart design/);
  assert.equal(old.subscribes, 1);
});
