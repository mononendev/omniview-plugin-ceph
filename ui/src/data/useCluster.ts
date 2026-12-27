import { useMemo } from 'react';

import { clusterOf, isUpdating, type ClusterBody } from '../ceph';
import { CLUSTER_TYPE } from '../ids';
import { MISMATCH, troubleOf, withHeld, type Trouble } from '../model/freshness';
import { useCephConnection, type CephConnection } from './connection';
import { useHeld } from './useHeld';
import { useRecords } from './useRecords';

export type ClusterRead = {
  readonly connection: CephConnection;
  readonly cluster: ClusterBody | undefined;
  readonly loading: boolean;
  /** Why what the pages show is old. Every page says it over what it shows. */
  readonly trouble: Trouble | undefined;
  /** Why the page cannot be drawn: the connection or the read of the cluster record failed. */
  readonly failure: string | undefined;
  readonly retry: () => void;
};

const LAPSED: Trouble = {
  kind: 'old', tone: 'warning', title: 'The data is not renewed', short: 'Old data', since: undefined, partly: false, text: 'The plugin does not answer any more. What is shown is the last that it said.',
};

/** The cluster record of a connection: the one the Overview draws. */
export function useCluster(plugin: string, connectionID: string | undefined): ClusterRead {
  const connection = useCephConnection(plugin, connectionID);
  const read = useRecords(connection, CLUSTER_TYPE);
  const record = read.records[0];
  const current = useMemo(() => (record === undefined ? undefined : clusterOf(record.record.body)), [record]);
  const renewed = useHeld(useMemo(() => (current?.parts ?? []).filter(isUpdating).map((part) => part.part), [current]), connectionID ?? '');
  const cluster = useMemo(() => (current === undefined ? undefined : withHeld(current, renewed)), [current, renewed]);
  const failed = read.state.kind === 'failed' ? read.state : undefined;
  const { conflict } = read;
  const lapsed = failed !== undefined && cluster !== undefined;
  const trouble = useMemo(() => (conflict === true ? MISMATCH : cluster === undefined ? undefined : (troubleOf(cluster) ?? (lapsed ? LAPSED : undefined))), [conflict, cluster, lapsed]);
  return {
    connection,
    cluster,
    trouble,
    loading: cluster === undefined && (connection.status === 'loading' || read.state.kind === 'loading'),
    // A cluster that was read stays on the page, under what says that it is old.
    failure: (cluster === undefined ? failed?.message : undefined) ?? (connection.status === 'ready' && read.state.kind === 'ready' && cluster === undefined ? 'The cluster record could not be read.' : undefined),
    retry: failed?.retry ?? connection.retry,
  };
}
