import { A2AClient, Seen, explain, follow, loadIdentity } from '../core/a2a';

/**
 * The editor's A2A client, run against a real door — by `cmd/magi/a2aeditor_test.go`, which opens the
 * loopback door of stage 2 in front of a real companion and runs this under node AND under the
 * Electron VS Code ships, because the point of the exercise is BoringSSL (proposal §5.3 (a)).
 *
 * Env: A2A_URL (the endpoint), A2A_CFG (the directory holding fleet-key.pem / fleet-cert.pem),
 * A2A_PIN (the door's fingerprint; this machine's own when unset), A2A_ACTION (list | hand),
 * A2A_TEXT. Output: one line per fact, read by the Go test. Exit 0 on success, 2 on a refusal.
 */
async function main(): Promise<number> {
  const v = process.versions as NodeJS.ProcessVersions & { electron?: string };
  console.log(`runtime node=${v.node} electron=${v.electron ?? 'none'} openssl=${v.openssl}`);
  const id = loadIdentity(process.env.A2A_CFG ?? '');
  if (!id) { console.log('error no identity'); return 2; }
  const cl = new A2AClient(process.env.A2A_URL ?? '', id, process.env.A2A_PIN || id.fingerprint);
  try {
    if ((process.env.A2A_ACTION ?? 'list') === 'list') {
      await cl.list();
      console.log('ok');
      return 0;
    }
    const seen = new Seen();
    const ctl = new AbortController();
    let said = false;
    const sent = cl.send(process.env.A2A_TEXT ?? 'probe', '— asked by probe', false, (ev) => {
      seen.event(ev);
      if (seen.id && !said) { said = true; console.log(`taken ${seen.id}`); }
    }, ctl.signal);
    const closing = await follow(cl, seen, 'design', () => undefined, ctl.signal, sent);
    if (closing) { console.log(`stopped ${closing}`); return 2; }
    const h = seen.handover();
    console.log(h.done ? `answer ${h.answer}` : `stopped ${h.news ?? ''}`);
    return h.done ? 0 : 2;
  } catch (e) {
    console.log(`error ${explain(e, 'design') ?? (e instanceof Error ? e.message : String(e))}`);
    return 2;
  }
}

void main().then((code) => process.exit(code));
