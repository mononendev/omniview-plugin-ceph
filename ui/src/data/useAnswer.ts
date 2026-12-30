import { jsonToValue, useBinding, valueToJSON, type ReadBinding } from '@omniviewdev/runtime/ui/v2';
import { useMemo } from 'react';

import { clusterOf, type AnswerData } from '../ceph';
import { CLUSTER_TYPE } from '../ids';
import { readKey, withHeldDoubt } from '../model/freshness';
import type { CephConnection } from './connection';
import { useReadFailure } from './readFailure';
import { useAgain } from './useAgain';
import { useDue, type Wait } from './useDue';
import { useHeld } from './useHeld';
import { useRecords } from './useRecords';

const STALE: readonly string[] = ['stale'];
/** The code of a failure that the host tells by its phase alone. */
const PHASE_CODES: Readonly<Record<string, string>> = { 'not-found': 'NOT_FOUND', replaced: 'NOT_FOUND', denied: 'FORBIDDEN', unavailable: 'UNAVAILABLE' };
const NOTHING: readonly string[] = [];
const NO_WAITS: readonly Wait[] = [];

/** What a page knows of the answer of one read action. */
export type Answer<T> = {
  readonly data: T | undefined;
  /** `idle` while nothing is asked; `failed` also beside data, which is then the last answer. */
  readonly state: 'idle' | 'loading' | 'ready' | 'failed';
  /** The code of the failure, for the page to say what it means. */
  readonly code: string | undefined;
  readonly message: string | undefined;
  /** Why it failed, in the plugin's words; undefined until they are read, or when the plugin does not know. The host's `message` never says why. */
  readonly reason?: string | undefined;
  readonly retry: () => void;
  /** Which delivery `data` is of (0 before the host answered). An equal answer is not a delivery: the runtime keeps data and generation for it. */
  readonly generation?: number;
  /** Asks the host to read again; rejects when it could not take the request. `retry` is this, with the rejection swallowed. */
  readonly ask?: () => Promise<void>;
};

/**
 * The answer of one read action of the connection. The host runs the action when the page asks and again when the cluster changes, as the action's descriptor says; nothing here runs on a timer. `params` is what the action
 * takes, compared by what it says and not by identity; undefined asks nothing.
 */
export function useAnswer<T>(connection: CephConnection, action: string, params: Readonly<Record<string, unknown>> | undefined): Answer<T> {
  const { plugin, status } = connection;
  const id = connection.connection;
  const input = params === undefined ? undefined : JSON.stringify(params);
  const binding = useMemo<ReadBinding | undefined>(
    () => (status === 'ready' && id !== undefined && input !== undefined ? { source: 'read', plugin, action, target: { route: { connection: id } }, params: jsonToValue(JSON.parse(input)) } : undefined),
    [status, id, input, plugin, action],
  );
  const result = useBinding(binding);
  const { refresh } = result;
  const retry = useMemo(
    () => () => {
      void refresh().catch(() => {});
    },
    [refresh],
  );
  const { generation } = result;
  useAgain(result.state.error?.code === 'UNAVAILABLE', readKey(clusterOf(useRecords(connection, CLUSTER_TYPE).records[0]?.record.body), 'osdmap'), retry);
  const answer = useMemo(() => (result.data === undefined ? undefined : (valueToJSON(result.data) as T)), [result.data]);
  const told = (answer as { readonly data?: AnswerData } | undefined)?.data;
  const stale = told?.stale === true;
  const late = useDue(stale ? [{ id: 'answer', from: told.at, ms: 0 }] : NO_WAITS).length > 0;
  const held = useHeld(stale ? STALE : NOTHING, `${id ?? ''} ${action} ${input ?? ''}`).length > 0;
  const data = useMemo(() => (answer === undefined || !held ? answer : late ? { ...answer, data: { ...told, late } } : withHeldDoubt(answer)), [answer, told, held, late]);
  const { phase, error } = result.state;
  const broken = id !== undefined && input !== undefined && binding !== undefined && phase !== 'ready' && phase !== 'idle' && phase !== 'loading' && error?.code !== 'CONFLICT';
  // The host tells some failures by the phase alone, without an error (measured in Omniview 0.37.0: a read whose object
  // is gone is the phase not-found and nothing more): the code then comes from the phase.
  const code = error?.code ?? PHASE_CODES[phase];
  const reason = useReadFailure(broken ? { plugin, connection: id, action, input, code } : undefined);
  if (input === undefined) return { data: undefined, state: 'idle', code: undefined, message: undefined, retry, generation, ask: refresh };
  if (status === 'failed') return { data: undefined, state: 'failed', code: undefined, message: connection.message, retry: connection.retry, generation, ask: refresh };
  if (binding === undefined) return { data: undefined, state: 'loading', code: undefined, message: undefined, retry, generation, ask: refresh };
  if (error?.code === 'CONFLICT') return { data: undefined, state: 'failed', code: error.code, message: error.message, retry, generation, ask: refresh };
  if (phase === 'ready') return { data, state: 'ready', code: undefined, message: undefined, retry, generation, ask: refresh };
  if (phase === 'idle' || phase === 'loading') return { data, state: data === undefined ? 'loading' : 'ready', code: undefined, message: undefined, retry, generation, ask: refresh };
  return { data, state: 'failed', code, message: error?.message ?? 'The answer could not be read.', reason, retry, generation, ask: refresh };
}
