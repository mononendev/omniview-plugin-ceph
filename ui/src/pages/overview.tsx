import { CellView, EmptyState, ListRows, Notice, PageHeader, SectionCard, StatStrip, Stack, ViewFrame, type ListRow, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo } from 'react';

import { PART_LABEL, PART_ROLE, formatBytes, partWords, rateWords, unreadParts, type ClusterBody, type HealthCheck } from '../ceph';
import { useCluster } from '../data/useCluster';
import { OVERVIEW_PAGE } from '../kinds';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Overview';

/** The words of the notice over a cluster the backend cannot reach: what is shown is the last it read. */
export function connectionWords(cluster: ClusterBody): string | undefined {
  switch (cluster.connection.state) {
    case 'lost':
      return `The hosts of this cluster have not answered${cluster.connection.since === undefined ? '' : ` since ${new Date(cluster.connection.since).toLocaleString()}`}. What is shown is what was read before.`;
    case 'mismatch':
      return 'The hosts of this connection now reach another cluster. Nothing from it is shown.';
    default:
      return undefined;
  }
}

const capacityItems = (cluster: ClusterBody): readonly StatItem[] => {
  const { total_bytes: total, used_bytes: used, avail_bytes: avail } = cluster.capacity ?? {};
  const percent = total === undefined || used === undefined || total === 0 ? undefined : Math.round((used / total) * 100);
  return [
    { label: 'Raw capacity', value: total === undefined ? 'Not reported' : formatBytes(total) },
    { label: 'Raw used', value: used === undefined ? 'Not reported' : formatBytes(used), ...(percent === undefined ? {} : { note: `${percent}% of raw capacity` }), ...(percent !== undefined && percent >= 85 ? { tone: 'warning' as const } : {}) },
    { label: 'Raw available', value: avail === undefined ? 'Not reported' : formatBytes(avail) },
  ];
};

const ioItems = (cluster: ClusterBody): readonly StatItem[] => {
  const client = cluster.io?.client;
  return [
    { label: 'Client read', value: rateWords(client?.read_bytes_sec, 'bytes') },
    { label: 'Client write', value: rateWords(client?.write_bytes_sec, 'bytes') },
    { label: 'Read IOPS', value: rateWords(client?.read_ops_sec, 'ops') },
    { label: 'Write IOPS', value: rateWords(client?.write_ops_sec, 'ops') },
  ];
};

const countItems = (cluster: ClusterBody): readonly StatItem[] => {
  const { osds, pools, problem_pgs: problems, mons } = cluster.counts;
  const items: StatItem[] = [
    osds === undefined ? { label: 'OSDs up', value: 'Not read' } : { label: 'OSDs up', value: `${osds.up} / ${osds.total}`, ...(osds.up < osds.total ? { tone: 'error' as const } : {}) },
    osds === undefined ? { label: 'OSDs in', value: 'Not read' } : { label: 'OSDs in', value: `${osds.in} / ${osds.total}`, ...(osds.in < osds.total ? { tone: 'warning' as const } : {}) },
    { label: 'Pools', value: pools ?? 'Not read' },
    problems === undefined
      ? { label: 'Problem PGs', value: 'Not read' }
      : { label: 'Problem PGs', value: problems.truncated ? `${problems.total}+` : problems.total, ...(problems.total > 0 ? { tone: 'warning' as const } : {}) },
    mons === undefined
      ? { label: 'Monitors in quorum', value: 'Not read' }
      : mons.in_quorum === undefined
        ? { label: 'Monitors', value: mons.total, note: 'Quorum not reported' }
        : { label: 'Monitors in quorum', value: `${mons.in_quorum} / ${mons.total}`, ...(mons.in_quorum < mons.total ? { tone: 'warning' as const } : {}) },
  ];
  return items;
};

const checkRows = (checks: readonly HealthCheck[]): readonly ListRow[] =>
  checks.map((check) => ({
    id: check.code,
    title: check.code,
    detail: check.message,
    meta: (
      <CellView
        cell={{
          kind: 'status',
          label: check.muted ? `${check.severity} (muted)` : check.severity,
          role: check.muted ? 'stopped' : check.severity === 'HEALTH_ERR' ? 'error' : 'attention',
        }}
      />
    ),
  }));

function Overview({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route } = context;
  const read = useCluster(plugin, route.connection);
  const { cluster, connection } = read;
  const unread = useMemo(() => (cluster === undefined ? [] : unreadParts(cluster)), [cluster]);

  let body;
  if (read.failure !== undefined) {
    body = <EmptyState icon="octagon-x" title="The cluster could not be read" hint={read.failure} action={{ label: 'Retry', onSelect: read.retry }} />;
  } else if (cluster === undefined) {
    body = <EmptyState icon="loader" title="Reading the cluster" />;
  } else {
    const lost = connectionWords(cluster);
    const checks = cluster.health?.checks ?? [];
    body = (
      <Stack gap={12}>
        {lost === undefined ? null : <Notice tone="warning">{lost}</Notice>}
        {unread.length === 0 ? null : <Notice tone="warning">{`${unread.length} of ${cluster.parts.length} parts of the cluster are not fresh. A value that was not read is shown as not read, never as zero.`}</Notice>}
        <StatStrip label="Cluster" items={countItems(cluster)} />
        <StatStrip label="Capacity" items={capacityItems(cluster)} />
        <StatStrip label="Client I/O" items={ioItems(cluster)} />
        <SectionCard title="Health checks" count={cluster.health === undefined ? undefined : checks.length}>
          {cluster.health === undefined ? (
            <Notice tone="warning">The health of the cluster was not read.</Notice>
          ) : checks.length === 0 ? (
            <Notice tone="success">No health check is raised.</Notice>
          ) : (
            <ListRows label="Health checks" rows={checkRows(checks)} />
          )}
        </SectionCard>
        {unread.length === 0 ? null : (
          <SectionCard title="Parts that are not fresh" count={unread.length}>
            <ListRows
              label="Parts that are not fresh"
              rows={unread.map((part) => ({
                id: part.part,
                title: part.part,
                detail: partWords(part),
                meta: <CellView cell={{ kind: 'status', label: PART_LABEL[part.state], role: PART_ROLE[part.state] }} />,
              }))}
            />
          </SectionCard>
        )}
      </Stack>
    );
  }

  const status = cluster?.health?.status;
  return (
    <ViewFrame
      label="Ceph overview"
      header={
        <PageHeader
          title={TITLE}
          subtitle={connection.name ?? PLUGIN_NAME}
          tile={TILE}
          facts={[
            ...(cluster === undefined || cluster.release.name === '' ? [] : [{ text: `Ceph ${cluster.release.name}${cluster.release.mixed ? ' (upgrading)' : ''}` }]),
            ...(status === undefined ? [] : [{ text: status.replace('HEALTH_', '') }]),
            ...(cluster === undefined ? [] : [{ text: cluster.fsid }]),
          ]}
        />
      }
    >
      {body}
    </ViewFrame>
  );
}

/** The page a connection opens: the health of the cluster, what it holds, and what could not be read. */
export const overviewPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'layout-template', layout: 'frame', Body: Overview } satisfies CustomPageV1;

export { OVERVIEW_PAGE };
