import { useMemo } from 'react';

import { clusterOf, type ClusterBody } from '../ceph';
import { CLUSTER_TYPE } from '../kinds';
import { useCephConnection, type CephConnection } from './connection';
import { useRecords } from './useRecords';

export type ClusterRead = {
  readonly connection: CephConnection;
  readonly cluster: ClusterBody | undefined;
  readonly loading: boolean;
  /** Why the page cannot be drawn: the connection or the read of the cluster record failed. */
  readonly failure: string | undefined;
  readonly retry: () => void;
};

/** The cluster record of a connection: the one the Overview draws. */
export function useCluster(plugin: string, connectionID: string | undefined): ClusterRead {
  const connection = useCephConnection(plugin, connectionID);
  const read = useRecords(connection, CLUSTER_TYPE);
  const record = read.records[0];
  const cluster = useMemo(() => (record === undefined ? undefined : clusterOf(record.record.body)), [record]);
  const failed = read.state.kind === 'failed' ? read.state : undefined;
  return {
    connection,
    cluster,
    loading: cluster === undefined && (connection.status === 'loading' || read.state.kind === 'loading'),
    failure: failed?.message ?? (connection.status === 'ready' && read.state.kind === 'ready' && cluster === undefined ? 'The cluster record could not be read.' : undefined),
    retry: failed?.retry ?? connection.retry,
  };
}
