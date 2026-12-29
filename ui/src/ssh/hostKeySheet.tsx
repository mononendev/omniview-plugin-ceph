import { FormActions, KeyValue, Notice, Sheet, Stack, Text, type KeyValueRow } from '@omniviewdev/kit';
import { callAction, jsonToValue, parseAppError, runAction, valueToJSON, type PluginActionRequest, type Value } from '@omniviewdev/runtime/ui/v2';
import { useEffect, useState } from 'react';

import { PROVIDER } from '../ids';

import { compareText, endpointText, REFUSED_CLASSES, sshStateOf, STATE_LABELS, type OfferedKey, type SSHState } from './hostKey';

/** The actions of the backend (`pkg/plugin/ssh.go`). They run on the plugin, not on a started connection: a host key is approved while the connection cannot start. */
const ACTION = { state: 'ssh-state', check: 'ssh-check-host-key', trust: 'ssh-trust-host-key' } as const;

/** The connection that an action is about is a parameter: the route is empty. The window sends such a request only for a page of scope `plugin`, so the sheet works on no other. */
const pluginRequest = (action: string, input: Value): PluginActionRequest => ({ route: { connection: '' }, action, input });

export type HostKeySheetProps = {
  /** The id of the connection whose nodes are shown. */
  readonly connection: string;
  /** What a person calls the connection. */
  readonly name?: string | undefined;
  readonly onClose: () => void;
  /** Told after a key was approved. A page that connects at once answers whether the connection started, and the sheet then says so; a page that answers nothing leaves it to the person. */
  readonly onTrusted?: (() => Promise<boolean> | void) | undefined;
};

type Read = { readonly state: 'loading' } | { readonly state: 'ready'; readonly ssh: SSHState } | { readonly state: 'failed'; readonly message: string };

/**
 * The SSH host key of the node that runs ceph for a connection, in a kit sheet: how the node is reached and where its address came from, the key it offered when one waits for approval, and how to compare that key on the
 * node's own console. Check host key connects (the person asked for it); Trust this key asks the backend to append exactly the key it was offered with the fingerprint shown, and the host asks once more in its own confirmation
 * window. A changed, revoked or refused key is shown and never offered for approval. The actions are for people only: the backend hides them from agents. The same dialog, in the same words, as the Proxmox VE plugin's.
 */
export function HostKeySheet({ connection, name, onClose, onTrusted }: HostKeySheetProps) {
  const [read, setRead] = useState<Read>({ state: 'loading' });
  const [busy, setBusy] = useState<'check' | 'trust' | undefined>();
  const [error, setError] = useState<string>();
  const [trusted, setTrusted] = useState<string>();
  // The node the sheet shows, once the backend has picked it: a check and an approval are about that node.
  const [node, setNode] = useState<string>();

  const input = (extra: Record<string, string> = {}) => jsonToValue({ connection, ...(node === undefined ? {} : { node }), ...extra });

  useEffect(() => {
    const abort = new AbortController();
    callAction({ pluginID: PROVIDER, request: pluginRequest(ACTION.state, jsonToValue({ connection })), signal: abort.signal })
      .then((answer) => {
        if (abort.signal.aborted) return;
        const ssh = sshStateOf(valueToJSON(answer));
        setRead({ state: 'ready', ssh });
        if (ssh.configured) setNode(ssh.node);
      })
      .catch((failure: unknown) => {
        if (!abort.signal.aborted) setRead({ state: 'failed', message: parseAppError(failure).detail });
      });
    return () => abort.abort();
  }, [connection]);

  const check = async () => {
    setBusy('check');
    setError(undefined);
    setTrusted(undefined);
    try {
      const answer = await callAction({ pluginID: PROVIDER, request: pluginRequest(ACTION.check, input()) });
      setRead({ state: 'ready', ssh: sshStateOf(valueToJSON(answer)) });
    } catch (failure) {
      setError(parseAppError(failure).detail);
    } finally {
      setBusy(undefined);
    }
  };

  const trust = async (key: OfferedKey) => {
    setBusy('trust');
    setError(undefined);
    const outcome = await runAction({ pluginID: PROVIDER, request: pluginRequest(ACTION.trust, input({ fingerprint: key.fingerprint })) });
    setBusy(undefined);
    if (outcome.status === 'ok') {
      const added = `The ${key.algorithm} key ${key.fingerprint} of ${key.hop} was added to ${key.knownHostsFile}.`;
      const connecting = onTrusted?.();
      const settled = (state: string) => setRead((previous) => (previous.state === 'ready' && previous.ssh.configured ? { state: 'ready', ssh: { ...previous.ssh, state, hostKey: undefined, failure: undefined } } : previous));
      settled(connecting === undefined ? 'idle' : 'connecting');
      setTrusted(`${added} ${connecting === undefined ? 'Connect now.' : 'Connecting…'}`);
      if (connecting === undefined) return;
      const started = await connecting.catch(() => false);
      setTrusted(`${added} ${started ? 'The cluster is connected.' : 'The cluster did not start. The page behind this dialog says why.'}`);
      // The backend says how the node is reached now; it can also offer the next key, of another node.
      try {
        setRead({ state: 'ready', ssh: sshStateOf(valueToJSON(await callAction({ pluginID: PROVIDER, request: pluginRequest(ACTION.state, input()) }))) });
      } catch {
        settled(started ? 'connected' : 'failed');
      }
    } else if (outcome.status === 'error') {
      setError(outcome.message);
    }
    // `cancelled` and `denied` change nothing: the person (or the host) said no.
  };

  let body;
  let pending: OfferedKey | undefined;
  if (read.state === 'loading') {
    body = (
      <Notice tone="info" live="status">
        Reading the SSH state…
      </Notice>
    );
  } else if (read.state === 'failed') {
    body = (
      <Notice tone="error" title="Could not read the SSH state">
        {read.message}
      </Notice>
    );
  } else if (!read.ssh.configured) {
    body = (
      <Notice tone="info" title={read.ssh.failure?.title ?? 'SSH not configured'}>
        {[read.ssh.failure?.message, read.ssh.failure?.suggestion].filter(Boolean).join(' ')}
      </Notice>
    );
  } else {
    const ssh = read.ssh;
    pending = ssh.hostKey;
    const refused = ssh.failure !== undefined && REFUSED_CLASSES.has(ssh.failure.class) ? ssh.failure : undefined;
    const reach: KeyValueRow[] = [
      { label: 'Node', value: ssh.node },
      { label: 'State', value: STATE_LABELS[ssh.state] ?? ssh.state },
      { label: 'Address', value: ssh.endpoint === undefined ? undefined : endpointText(ssh.endpoint), mono: true },
      { label: 'Address from', value: ssh.endpoint?.detail },
      ...(ssh.endpoint !== undefined && ssh.endpoint.jumps.length > 0 ? [{ label: 'Through', value: ssh.endpoint.jumps.join(' → '), mono: true }] : []),
      ...(ssh.nodes.length > 1 ? [{ label: 'Nodes, in order', value: ssh.nodes.join(', ') }] : []),
    ];
    const shown = pending ?? refused?.hostKey;
    body = (
      <Stack gap={12}>
        {ssh.endpoint?.note ? <Notice tone="warning">{ssh.endpoint.note}</Notice> : null}
        <KeyValue rows={reach} />
        {shown === undefined ? null : (
          <KeyValue
            rows={[
              { label: 'Offered by', value: shown.hop },
              { label: 'From address', value: shown.address, mono: true },
              { label: 'Key type', value: shown.algorithm, mono: true },
              { label: 'Fingerprint', value: shown.fingerprint, mono: true },
              { label: pending === undefined ? 'Recorded in' : 'Will be added to', value: shown.knownHostsLine > 0 ? `${shown.knownHostsFile}, line ${shown.knownHostsLine}` : shown.knownHostsFile, mono: true },
            ]}
          />
        )}
        {pending === undefined ? null : (
          <Notice tone="warning" title="Compare before you trust">
            {compareText(pending)}
          </Notice>
        )}
        {refused === undefined ? null : (
          <Notice tone="error" title={refused.title}>
            {`${refused.message} ${refused.suggestion}`}
          </Notice>
        )}
        {ssh.failure !== undefined && refused === undefined && ssh.failure.class !== 'host_key_unknown' ? (
          <Notice tone="error" title={ssh.failure.title}>
            {`${ssh.failure.message} ${ssh.failure.suggestion}`}
          </Notice>
        ) : null}
        {pending === undefined && refused === undefined && ssh.state !== 'connected' ? <Text tone="muted">Check host key connects to the node to read the key it offers. Nothing is trusted until you approve it.</Text> : null}
        {trusted === undefined ? null : (
          <Notice tone="success" live="status">
            {trusted}
          </Notice>
        )}
        {error === undefined ? null : (
          <Notice tone="error" live="alert">
            {error}
          </Notice>
        )}
      </Stack>
    );
  }

  const ready = read.state === 'ready' && read.ssh.configured;
  const primary =
    pending !== undefined
      ? { label: 'Trust this key', icon: 'shield-check' as const, onSelect: () => void trust(pending), busy: busy === 'trust', ...(busy === undefined ? {} : { disabledReason: 'Working…' }) }
      : {
          label: 'Check host key',
          icon: 'fingerprint' as const,
          onSelect: () => void check(),
          busy: busy === 'check',
          ...(!ready ? { disabledReason: 'SSH is not available for this cluster' } : busy === undefined ? {} : { disabledReason: 'Working…' }),
        };

  return (
    <Sheet
      title={`SSH host key of ${name ?? connection}`}
      icon="key-round"
      size="standard"
      meta="Compare the key on the node's own console before you trust it."
      onClose={onClose}
      // While a key waits for approval the safe answer is under Enter: the lane is drawn anew for each offered key, with the focus on Cancel, so that the focus is never on Trust (not after Check host key either).
      footer={
        pending === undefined ? (
          <FormActions primary={primary} cancel={{ label: 'Close', onSelect: onClose }} />
        ) : (
          <FormActions key={pending.fingerprint} primary={primary} cancel={{ label: 'Cancel', onSelect: onClose }} autoFocus="cancel" />
        )
      }
    >
      {body}
    </Sheet>
  );
}
