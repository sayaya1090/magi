import * as vscode from 'vscode';
import { Companion } from './workspace';
import { Handed, dispatchLabel, handState, peerLabel, peers } from '../core/handoff';
import { A2AClient, Seen, endpointOf, explain, follow, loadIdentity } from '../core/a2a';
import { configDir } from '../core/workspace';
import { Response } from '../core/protocol';

/**
 * Asking another companion on this machine to do something, and watching it.
 *
 * The fleet list has been on the panel for a while; this is the verb that makes it worth listing.
 * It is the only place this extension dials a socket that is not this workspace's — the request goes
 * to the other companion's own daemon, because that is whose work it becomes.
 */
export class HandOff implements vscode.Disposable {
  private readonly work: Handed[] = [];
  /**
   * Work handed over through A2A, and the stream that follows each. Kept beside `work` rather than in
   * it: a `Handed` is drawn by a panel, and a controller is not something a panel can be sent.
   */
  private readonly streams = new Map<Handed, AbortController>();
  private readonly changed = new vscode.EventEmitter<Handed[]>();
  readonly onChanged = this.changed.event;

  constructor(private readonly companion: Companion, private readonly me: string) {}

  /** What has been handed over, newest first, for a panel to draw. */
  get handed(): Handed[] { return this.work.slice().reverse(); }

  commands(): vscode.Disposable[] {
    return [
      vscode.commands.registerCommand('magi.handOff', () => void this.ask()),
    ];
  }

  private async ask(): Promise<void> {
    const caps = await this.companion.caps();
    if (caps === null) {
      void vscode.window.showWarningMessage('magi: could not read companion capabilities; check the connection and retry.');
      return;
    }
    if (!caps.has('roster')) {
      void vscode.window.showWarningMessage('magi: this companion cannot list the others on this machine.');
      return;
    }
    const list = peers(await this.companion.ask('roster')).filter((p) => p.socket !== this.companion.socket);
    if (!list.length) {
      void vscode.window.showInformationMessage('magi: no other companion is running on this machine.');
      return;
    }
    const pick = await vscode.window.showQuickPick(
      list.map((p) => ({
        label: peerLabel(p),
        description: [p.state, p.workdir].filter(Boolean).join(' · '),
        peer: p,
      })),
      { title: 'magi — ask which companion' },
    );
    if (!pick) return;
    const text = await vscode.window.showInputBox({
      title: `magi — ask ${pick.label}`,
      prompt: 'What should they do? They answer in their own transcript — there is no reply channel.',
      ignoreFocusOut: true,
    });
    if (!text) return;
    // Question or request, because the far side treats them differently — a question is answered
    // read-only, a request may change their workspace.
    const kind = await vscode.window.showQuickPick(
      [{ label: 'a request', looking: false, description: 'they may change their own workspace' },
       { label: 'a question', looking: true, description: 'they only look and answer' }],
      { title: 'magi — which is it' },
    );
    if (!kind) return;

    // Through their A2A endpoint: since the cutover (stage 4) the one way work is handed over. A
    // companion with no endpoint is told what is missing and nothing is sent: the socket methods that
    // handed work over before answer only a refusal now.
    const cfg = configDir();
    const url = endpointOf(pick.peer.socket, cfg);
    if (!url) {
      void vscode.window.showWarningMessage(`magi: ${pick.label} has no A2A door: its magi is older than A2A, ` +
        `or has not been restarted since magi was upgraded. Upgrade magi and restart ${pick.label}. Nothing was sent.`);
      return;
    }
    const id = loadIdentity(cfg);
    if (!id) {
      void vscode.window.showWarningMessage(`magi: this machine has no fleet identity to present at ${pick.label}'s ` +
        `door (fleet-cert.pem and fleet-key.pem in ${cfg}). Start magi once to make one. Nothing was sent.`);
      return;
    }
    await this.askA2A(new A2AClient(url, id), pick.label, pick.peer.socket, text, kind.looking);
  }

  /**
   * Hand the work over with SendStreamingMessage and follow it on the same stream.
   *
   * The first event is the task, and its id is the receipt. A refusal is the companion's own sentence;
   * a door or a companion too old for this says so and is not retried (D4, D5).
   */
  private async askA2A(cl: A2AClient, who: string, socket: string, text: string, looking: boolean): Promise<void> {
    const seen = new Seen();
    const ctl = new AbortController();
    let w: Handed | null = null;
    const draw = (): void => {
      if (!w) return;
      const { line, over } = handState({ ok: true, handover: seen.handover() } as Response);
      w.line = line;
      w.over = over;
      this.changed.fire(this.handed);
    };
    let sent: Promise<void> = Promise.resolve();
    const taken = new Promise<void>((resolve, reject) => {
      sent = cl.send(text, dispatchLabel(this.me), looking, (ev) => {
        seen.event(ev);
        if (seen.id) resolve();
        draw();
      }, ctl.signal);
      sent.then(() => reject(new Error('the door closed the stream before the work was taken')), reject);
    });
    try {
      await taken;
    } catch (e) {
      ctl.abort();
      const said = explain(e, who) ?? (e instanceof Error ? e.message : String(e));
      void vscode.window.showWarningMessage(`magi: ${who} did not take it — ${said}`);
      return;
    }
    w = { socket, who, receipt: seen.id, asked: text };
    this.work.push(w);
    this.streams.set(w, ctl);
    draw();
    void vscode.window.showInformationMessage(`magi: ${who} took it (${seen.id.slice(-6)}).`);
    const closing = await follow(cl, seen, who, draw, ctl.signal, sent);
    this.streams.delete(w);
    if (closing && !seen.ended) {
      w.line = `stopped: ${closing}`;
      w.over = true;
      this.changed.fire(this.handed);
    }
  }

  dispose(): void {
    for (const ctl of this.streams.values()) ctl.abort();
    this.streams.clear();
    this.changed.dispose();
  }
}
