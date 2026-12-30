import type { ResourceReference } from '@omniviewdev/runtime/ui/v2';
import { useMemo } from 'react';

import { clusterOf, isUpdating, type ClusterBody } from '../ceph';
import { CLUSTER_TYPE } from '../ids';
import { MISMATCH, troubleOf, withHeld, withLate, type Trouble } from '../model/freshness';
import { useCephConnection, type CephConnection } from './connection';
import { LATE_MS, useDue, type Wait } from './useDue';
import { useHeld } from './useHeld';
import { useRecords } from './useRecords';

export type ClusterRead = {
  readonly connection: CephConnection;
  readonly cluster: ClusterBody | undefined;
  /** The reference of the cluster record, with its incarnation: the target of a change. */
  readonly reference: ResourceReference | undefined;
  readonly loading: boolean;
  /** Why what the pages show is old. Every page says it over what it shows. */
  readonly trouble: Trouble | undefined;
  /** Why the page cannot be drawn: the connection or the read of the cluster record failed. */
  readonly failure: string | undefined;
  readonly retry: () => void;
};

const NO_WAITS: readonly Wait[] = [];
/** The mark that data is being renewed stays: the cluster changes again and again. */
const RESTLESS: readonly Wait[] = [{ id: 'restless', ms: LATE_MS }];

const LAPSED: Trouble = {
  kind: 'old', tone: 'warning', title: 'The data is not renewed', short: 'Old data', since: undefined, partly: false, text: 'The plugin does not answer any more. What is shown is the last that it said.',
};

/** The cluster record of a connection: the one the Overview draws. */
export function useCluster(plugin: string, connectionID: string | undefined): ClusterRead {
  const connection = useCephConnection(plugin, connectionID);
  const read = useRecords(connection, CLUSTER_TYPE);
  const record = read.records[0];
  const { late } = read;
  const current = useMemo(() => {
    const body = record === undefined ? undefined : clusterOf(record.record.body);
    return body === undefined || late.length === 0 ? body : { ...body, parts: withLate(body.parts, late) };
  }, [record, late]);
  const renewed = useHeld(useMemo(() => (current?.parts ?? []).filter(isUpdating).map((part) => part.part), [current]), connectionID ?? '');
  const restless = useDue(renewed.length === 0 ? NO_WAITS : RESTLESS).length > 0;
  const cluster = useMemo<ClusterBody | undefined>(() => {
    const held = current === undefined ? undefined : withHeld(current, renewed);
    return held !== undefined && restless ? { ...held, restless } : held;
  }, [current, renewed, restless]);
  const failed = read.state.kind === 'failed' ? read.state : undefined;
  const { conflict } = read;
  const lapsed = failed !== undefined && cluster !== undefined;
  const trouble = useMemo(() => (conflict === true ? MISMATCH : cluster === undefined ? undefined : (troubleOf(cluster) ?? (lapsed ? LAPSED : undefined))), [conflict, cluster, lapsed]);
  return {
    connection,
    cluster,
    reference: record?.record.reference,
    trouble,
    loading: cluster === undefined && (connection.status === 'loading' || read.state.kind === 'loading'),
    // A cluster that was read stays on the page, under what says that it is old.
    failure: (cluster === undefined ? failed?.message : undefined) ?? (connection.status === 'ready' && read.state.kind === 'ready' && cluster === undefined ? 'The cluster record could not be read.' : undefined),
    retry: failed?.retry ?? connection.retry,
  };
}
