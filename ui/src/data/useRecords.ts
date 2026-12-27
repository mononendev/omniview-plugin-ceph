import { listSourceStateOf, useBinding, type HostRecord, type ResourcesBinding } from '@omniviewdev/runtime/ui/v2';
import type { ListSource } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo } from 'react';

import { clusterOf } from '../ceph';
import { CLUSTER_TYPE, PART_OF_TYPE } from '../ids';
import { isWaiting, MISMATCH, partOf, readKey } from '../model/freshness';
import type { CephConnection } from './connection';
import { useAgain } from './useAgain';

/** What a page reads of one type of the connection. */
export type RecordsRead = {
  /** The type is in the cluster's catalog. False says the cluster does not serve it, which is not a failure. */
  readonly served: boolean;
  /** The records, once the binding has them. Empty before that. */
  readonly records: readonly HostRecord[];
  readonly state: ListSource<never>['state'];
  /** The backend serves nothing, because another cluster answers. */
  readonly conflict?: boolean;
  /** The records are all of what the type has. */
  readonly complete: boolean;
  readonly refreshing: boolean;
  readonly refresh: () => Promise<void>;
};

const NONE: readonly HostRecord[] = [];
const noRefresh = async (): Promise<void> => {};

/**
 * Every record of one type of the connection, as a `resources` binding reads them. Nothing is read until the connection is connected and its catalog serves the type; a type the catalog lacks is `served: false` and an
 * empty, ready list, and the page says what that means for it.
 */
export function useRecords(connection: CephConnection, type: string): RecordsRead {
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
  const cluster = clusterOf(useBinding(about).data?.[0]?.record.body);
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
    return { served: false, records: NONE, state: { kind: 'failed', message: connection.message, retry: connection.retry }, complete: false, refreshing: false, refresh: noRefresh };
  }
  if (status === 'loading') {
    return { served: false, records: NONE, state: { kind: 'loading' }, complete: false, refreshing: false, refresh: noRefresh };
  }
  if (!served) {
    return { served: false, records: NONE, state: { kind: 'ready' }, complete: true, refreshing: false, refresh: noRefresh };
  }
  if (conflict) return { served: true, records: NONE, state: { kind: 'failed', message: MISMATCH.text, retry }, conflict, complete: false, refreshing: false, refresh: noRefresh };
  const records = result.data ?? NONE;
  // The first seconds of a connection: the backend has not asked for this part yet, which is no failure. The read is asked again once the part is there.
  if (isWaiting(part) && cluster?.connection.state === 'ok' && records.length === 0) return { served: true, records: NONE, state: { kind: 'loading' }, complete: false, refreshing: false, refresh: noRefresh };
  const refreshing = result.state.phase === 'loading' && records.length > 0;
  return {
    served: true,
    records,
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

/** The bodies of records, as the backend builds them for the type. */
export const bodiesOf = <T>(records: readonly HostRecord[]): readonly T[] => records.map((record) => record.record.body as unknown as T);
