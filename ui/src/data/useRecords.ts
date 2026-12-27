import { listSourceStateOf, useBinding, type HostRecord, type ResourcesBinding } from '@omniviewdev/runtime/ui/v2';
import type { ListSource } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo } from 'react';

import { clusterOf, type Unread } from '../ceph';
import { CLUSTER_TYPE, PART_OF_TYPE } from '../ids';
import { isWaiting, MISMATCH, partOf, readKey, withLate } from '../model/freshness';
import type { CephConnection } from './connection';
import { useAgain } from './useAgain';
import { useLateParts } from './useDue';

/** What a page reads of one type of the connection. */
export type RecordsRead<T = unknown> = {
  /** The type is in the cluster's catalog. False says the cluster does not serve it, which is not a failure. */
  readonly served: boolean;
  /** The records, once the binding has them. Empty before that. */
  readonly records: readonly HostRecord[];
  /** The body of each record, as the backend builds them for the type, with the mark of the parts that wait too long. */
  readonly bodies: readonly T[];
  /** The names of those parts. */
  readonly late: readonly string[];
  readonly state: ListSource<never>['state'];
  /** The backend serves nothing, because another cluster answers. */
  readonly conflict?: boolean;
  /** The records are all of what the type has. */
  readonly complete: boolean;
  readonly refreshing: boolean;
  readonly refresh: () => Promise<void>;
};

const NONE: readonly HostRecord[] = [];
const NO_BODIES: readonly never[] = [];
const noRefresh = async (): Promise<void> => {};

function bodyOf<T>(record: HostRecord, late: readonly string[]): T {
  const body = record.record.body as unknown as T & { readonly unread?: readonly Unread[] };
  return late.length === 0 || body.unread === undefined ? body : { ...body, unread: withLate(body.unread, late) };
}

/**
 * Every record of one type of the connection, as a `resources` binding reads them. Nothing is read until the connection is connected and its catalog serves the type; a type the catalog lacks is `served: false` and an
 * empty, ready list, and the page says what that means for it.
 */
export function useRecords<T = unknown>(connection: CephConnection, type: string): RecordsRead<T> {
  const { plugin, status, types } = connection;
  const served = status === 'ready' && types?.has(type) === true;
  const connectionID = connection.connection;
  const binding = useMemo<ResourcesBinding | undefined>(
    () => (served && connectionID !== undefined ? { source: 'resources', plugin, connection: connectionID, type } : undefined),
    [served, plugin, connectionID, type],
  );
  const result = useBinding(binding);
  const { refresh } = result;
  // The binding of the cluster record is the one every page has: the host reads it once.
  const about = useMemo<ResourcesBinding | undefined>(
    () => (status === 'ready' && connectionID !== undefined && type !== CLUSTER_TYPE ? { source: 'resources', plugin, connection: connectionID, type: CLUSTER_TYPE } : undefined),
    [status, plugin, connectionID, type],
  );
  const beside = useBinding(about).data;
  const cluster = clusterOf((type === CLUSTER_TYPE ? result.data : beside)?.[0]?.record.body);
  const late = useLateParts(cluster);
  const records = result.data ?? NONE;
  const bodies = useMemo(() => records.map((record) => bodyOf<T>(record, late)), [records, late]);
  const part = partOf(cluster, PART_OF_TYPE[type] ?? '');
  // Another cluster answers: what is still here is not of the cluster that the page names now.
  const conflict = result.state.error?.code === 'CONFLICT';
  const retry = useMemo(
    () => () => {
      void refresh().catch(() => {});
    },
    [refresh],
  );

  useAgain(result.state.error?.code === 'UNAVAILABLE', readKey(cluster, PART_OF_TYPE[type] ?? ''), retry);

  if (status === 'failed') {
    return { served: false, records: NONE, bodies: NO_BODIES, late, state: { kind: 'failed', message: connection.message, retry: connection.retry }, complete: false, refreshing: false, refresh: noRefresh };
  }
  if (status === 'loading') {
    return { served: false, records: NONE, bodies: NO_BODIES, late, state: { kind: 'loading' }, complete: false, refreshing: false, refresh: noRefresh };
  }
  if (!served) {
    return { served: false, records: NONE, bodies: NO_BODIES, late, state: { kind: 'ready' }, complete: true, refreshing: false, refresh: noRefresh };
  }
  if (conflict) return { served: true, records: NONE, bodies: NO_BODIES, late, state: { kind: 'failed', message: MISMATCH.text, retry }, conflict, complete: false, refreshing: false, refresh: noRefresh };
  // The first seconds of a connection: the backend has not asked for this part yet, which is no failure. The read is asked again once the part is there.
  if (isWaiting(part) && cluster?.connection.state === 'ok' && records.length === 0) return { served: true, records: NONE, bodies: NO_BODIES, late, state: { kind: 'loading' }, complete: false, refreshing: false, refresh: noRefresh };
  const refreshing = result.state.phase === 'loading' && records.length > 0;
  return {
    served: true,
    records,
    bodies,
    late,
    state: listSourceStateOf(result.state, retry),
    complete: result.state.phase === 'ready' && result.state.coverage === 'complete',
    refreshing,
    refresh: async () => {
      try {
        await refresh();
      } catch {
        // A refresh that could not be taken is the binding's own failed state.
      }
    },
  };
}
