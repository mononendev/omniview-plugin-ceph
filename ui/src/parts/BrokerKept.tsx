import { Button, Notice, SectionCard, Status } from '@omniviewdev/kit';
import { callAction, jsonToValue, parseAppError, runAction, valueToJSON, type ActionRequest } from '@omniviewdev/runtime/ui/v2';
import { useEffect, useRef, useState } from 'react';

import type { KeptBroker, ShelfHost } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useRecords } from '../data/useRecords';
import { BROKER_ACTIONS, CLUSTER_TYPE } from '../ids';
import { objectOf } from '../ssh/hostKey';

import styles from './parts.module.css';

/** The words of the button that removes what a host keeps. The same in the Proxmox VE plugin. */
export const REMOVE_WORDS = 'Remove from the node';

/** What the section knows of one host: nothing yet, the question on its way, the host's answer, or why it could not answer. */
type Row = { readonly state: 'asking' } | { readonly state: 'told'; readonly kept: KeptBroker } | { readonly state: 'failed'; readonly message: string } | { readonly state: 'removing'; readonly kept: KeptBroker };

const text = (value: unknown): string => (typeof value === 'string' ? value : '');

/** Reads the answer of `broker-kept` or `broker-remove`. */
export function keptOf(value: unknown): KeptBroker | undefined {
  const body = objectOf(value);
  if (body === undefined || text(body.host) === '' || text(body.text) === '') return undefined;
  return {
    host: text(body.host),
    state: text(body.state),
    text: text(body.text),
    removable: body.removable === true,
    ...(typeof body.version === 'string' ? { version: body.version } : {}),
    ...(typeof body.size === 'number' ? { size: body.size } : {}),
    ...(body.used_by_others === true ? { used_by_others: true } : {}),
  };
}

/**
 * What each host keeps of the broker, asked when a person opens this section and again when they press Check again, and never by a timer or by a view of the shelves. A copy is there only with keep_broker in the
 * ssh section, or from a time when it was on. The removal is the person's: the host asks for their confirmation in its own window, and the backend offers it to no agent. The same words as the Proxmox VE plugin's.
 */
export function BrokerKept({ connection, hosts, onChanged }: { readonly connection: CephConnection; readonly hosts: readonly ShelfHost[]; /** Told after a removal that worked, so that the page reads its hosts again at once. */ readonly onChanged?: (() => void) | undefined }) {
  const reference = useRecords(connection, CLUSTER_TYPE).records[0]?.record.reference;
  const [open, setOpen] = useState(false);
  const [rows, setRows] = useState<ReadonlyMap<string, Row>>(new Map());
  const [error, setError] = useState<string>();
  const abort = useRef<AbortController>(undefined);
  useEffect(() => () => abort.current?.abort(), []);
  const id = connection.connection;
  // The hosts the broker can reach: the others say why in the table above.
  const names = hosts.filter((host) => host.state !== 'no_ssh' && host.state !== 'off' && host.state !== 'not_bundled').map((host) => host.name);
  const request = (action: string, input: Readonly<Record<string, unknown>>): ActionRequest | undefined =>
    reference === undefined || id === undefined ? undefined : { route: { connection: id }, reference, action, input: jsonToValue(input) };
  const set = (host: string, row: Row) => setRows((now) => new Map(now).set(host, row));

  const check = () => {
    abort.current?.abort();
    const stop = new AbortController();
    abort.current = stop;
    setError(undefined);
    for (const host of names) {
      const asked = request(BROKER_ACTIONS.kept, { host });
      if (asked === undefined) {
        set(host, { state: 'failed', message: 'The cluster is not read yet.' });
        continue;
      }
      set(host, { state: 'asking' });
      callAction({ pluginID: connection.plugin, request: asked, signal: stop.signal })
        .then((value) => {
          if (stop.signal.aborted) return;
          const kept = keptOf(valueToJSON(value));
          set(host, kept === undefined ? { state: 'failed', message: 'The answer could not be read.' } : { state: 'told', kept });
        })
        .catch((failure: unknown) => {
          if (!stop.signal.aborted) set(host, { state: 'failed', message: parseAppError(failure).detail });
        });
    }
  };

  const remove = async (kept: KeptBroker) => {
    const asked = request(BROKER_ACTIONS.remove, { host: kept.host });
    if (asked === undefined) return;
    setError(undefined);
    set(kept.host, { state: 'removing', kept });
    // No `reviewed`: the host asks the person in its own window, with the confirmation the backend declares.
    const outcome = await runAction({ pluginID: connection.plugin, request: asked });
    if (outcome.status === 'ok') {
      const after = keptOf(valueToJSON(outcome.value));
      set(kept.host, after === undefined ? { state: 'failed', message: 'The answer could not be read.' } : { state: 'told', kept: after });
      onChanged?.();
      return;
    }
    set(kept.host, { state: 'told', kept });
    if (outcome.status === 'error') setError(`${kept.host}: ${outcome.message}`);
  };

  const onOpenChange = (next: boolean) => {
    setOpen(next);
    // Asked by the person's opening, once: Check again asks again.
    if (next && rows.size === 0) check();
  };

  return (
    <SectionCard title="Broker on the hosts" collapse={{ open, onOpenChange }} pad>
      <div className={styles.pane}>
        <p className={styles.prose}>
          The shelf views upload the broker to each host for a read. With keep_broker in the ssh section of the cluster the broker stays on the host, in a private directory of the SSH account, for the next read. Opening this section asks each host what it holds; nothing asks again by itself.
        </p>
        {error === undefined ? null : <Notice tone="warning">{error}</Notice>}
        {names.length === 0 ? <p className={styles.prose}>No host is reached over SSH.</p> : null}
        <ul className={styles.actions} aria-label="What each host keeps of the broker">
          {names.map((host) => {
            const row = rows.get(host);
            return (
              <li key={host} className={styles.action}>
                <p className={styles.prose}>{host}</p>
                {row === undefined || row.state === 'asking' ? (
                  <Status role="progress">{`Asking ${host}`}</Status>
                ) : row.state === 'failed' ? (
                  <Status role="error">{row.message}</Status>
                ) : (
                  <>
                    <Status role={row.kept.used_by_others === true ? 'attention' : row.kept.state === 'kept' ? 'healthy' : row.kept.state === 'foreign_version' ? 'attention' : 'info'}>{row.kept.text}</Status>
                    {row.kept.removable && row.kept.used_by_others !== true ? (
                      <Button size="row" icon="trash" busy={row.state === 'removing'} onClick={() => void remove(row.kept)}>
                        {REMOVE_WORDS}
                      </Button>
                    ) : null}
                  </>
                )}
              </li>
            );
          })}
        </ul>
        {open && names.length > 0 ? (
          <div>
            <Button size="row" onClick={check}>
              Check again
            </Button>
          </div>
        ) : null}
      </div>
    </SectionCard>
  );
}
