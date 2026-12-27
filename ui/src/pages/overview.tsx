import { Button, CellView, DataTable, EmptyState, ListRows, Meter, Notice, PageHeader, ProgressBar, SectionCard, SectionGrid, StatStrip, Stack, Status, ViewFrame, type DataTableColumn, type MeterMark, type PageHeaderState, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo, useState } from 'react';

import { PART_LABEL, PART_ROLE, counted, formatBytes, formatCount, formatPercent, partName, partWords, rateWords, unreadParts, type ClusterBody, type NextActions, type PartBody, type Ratios } from '../ceph';
import { useAnswer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { ACTIONS, OVERVIEW_PAGE } from '../ids';
import { ActionList } from '../parts/ActionList';
import styles from '../parts/parts.module.css';
import { Answered } from '../parts/Shared';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Overview';

/** The next actions that are shown before a person asks for the rest. */
const FIRST_ACTIONS = 5;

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

/** The health of the cluster as its header says it. A health that was not read has no state: it is not "OK". */
export function healthState(cluster: ClusterBody): PageHeaderState {
  switch (cluster.health?.status) {
    case 'HEALTH_OK':
      return { label: 'Healthy', role: 'healthy' };
    case 'HEALTH_WARN':
      return { label: 'Warning', role: 'attention' };
    case 'HEALTH_ERR':
      return { label: 'Error', role: 'error' };
    default:
      return { label: 'Health not read', role: 'info' };
  }
}

/** The health in one line: the checks that are raised, most severe first, or that there are none. `found` are the warnings of the plugin's own analysis. */
export function healthLine(cluster: ClusterBody, found = 0): string {
  const checks = cluster.health?.checks;
  if (checks === undefined) return 'The health of the cluster was not read.';
  const raised = checks.filter((check) => !check.muted);
  const muted = checks.length - raised.length;
  const tail = muted === 0 ? '' : ` ${counted(muted, 'check')} ${muted === 1 ? 'is' : 'are'} muted.`;
  // A cluster that Ceph calls healthy can still lose data with one host: the line says so, because the state beside it does not.
  if (raised.length === 0) return `Ceph raises no health check${found === 0 ? '' : `, but the analysis found ${counted(found, 'risk')}`}.${tail}`;
  const order = [...raised].sort((a, b) => Number(b.severity === 'HEALTH_ERR') - Number(a.severity === 'HEALTH_ERR'));
  const first = order.slice(0, 3).map((check) => check.message);
  return `${first.join('; ')}${order.length > 3 ? `; and ${order.length - 3} more` : ''}.${tail}`;
}

const countItems = (cluster: ClusterBody): readonly StatItem[] => {
  const { osds, pools, problem_pgs: problems, mons, mgrs } = cluster.counts;
  return [
    osds === undefined ? { label: 'OSDs up', value: 'Not read' } : { label: 'OSDs up', value: `${osds.up} / ${osds.total}`, ...(osds.up < osds.total ? { tone: 'error' as const, note: `${osds.total - osds.up} down` } : {}) },
    osds === undefined ? { label: 'OSDs in', value: 'Not read' } : { label: 'OSDs in', value: `${osds.in} / ${osds.total}`, ...(osds.in < osds.total ? { tone: 'warning' as const, note: `${osds.total - osds.in} out` } : {}) },
    problems === undefined
      ? { label: 'PGs with problems', value: 'Not read' }
      : { label: 'PGs with problems', value: formatCount(problems.total), ...(problems.total > 0 ? { tone: 'warning' as const } : {}) },
    { label: 'Pools', value: pools ?? 'Not read' },
    mons === undefined
      ? { label: 'Monitors in quorum', value: 'Not read' }
      : mons.in_quorum === undefined
        ? { label: 'Monitors', value: mons.total, note: 'Quorum not reported' }
        : { label: 'Monitors in quorum', value: `${mons.in_quorum} / ${mons.total}`, ...(mons.in_quorum < mons.total ? { tone: 'warning' as const } : {}) },
    { label: 'Managers', value: mgrs ?? 'Not read' },
  ];
};

const ioItems = (cluster: ClusterBody): readonly StatItem[] => {
  const client = cluster.io?.client;
  return [
    { label: 'Read', value: rateWords(client?.read_bytes_sec, 'bytes'), ...(client?.read_ops_sec === undefined ? {} : { note: rateWords(client.read_ops_sec, 'ops') }) },
    { label: 'Write', value: rateWords(client?.write_bytes_sec, 'bytes'), ...(client?.write_ops_sec === undefined ? {} : { note: rateWords(client.write_ops_sec, 'ops') }) },
  ];
};

const ratioMarks = (total: number, ratios: Ratios | undefined): readonly MeterMark[] =>
  ratios === undefined
    ? []
    : [
        { at: ratios.nearfull * total, label: `Near full at ${formatPercent(100 * ratios.nearfull)}`, tone: 'warning', dashed: true },
        { at: ratios.full * total, label: `Full at ${formatPercent(100 * ratios.full)}`, tone: 'error', dashed: true },
      ];

function CapacityRow({ name, total, used, ratios }: { readonly name: string; readonly total: number | undefined; readonly used: number | undefined; readonly ratios: Ratios | undefined }) {
  if (total === undefined || used === undefined || total === 0) return <p className={styles.prose}>{`${name}: not reported.`}</p>;
  const fraction = used / total;
  const tone = ratios !== undefined && fraction >= ratios.backfillfull ? 'error' : ratios !== undefined && fraction >= ratios.nearfull ? 'warning' : undefined;
  return (
    <div className={styles.stepBody}>
      <span className={styles.copyHead}>
        <span>{name}</span>
        <span className={styles.muted}>{`${formatBytes(used)} of ${formatBytes(total)}`}</span>
      </span>
      <Meter label={name} max={total} valueText={formatPercent(100 * fraction)} valueWidth={4} parts={[{ value: used, label: `Used ${formatBytes(used)}`, ...(tone === undefined ? {} : { tone }) }]} marks={ratioMarks(total, ratios)} />
    </div>
  );
}

function Capacity({ cluster }: { readonly cluster: ClusterBody }) {
  const { capacity, ratios } = cluster;
  if (capacity === undefined) return <p className={styles.prose}>The capacity was not read.</p>;
  const classes = capacity.by_class ?? [];
  return (
    <div className={styles.pad}>
      <CapacityRow name="Raw capacity" total={capacity.total_bytes} used={capacity.used_bytes} ratios={ratios} />
      {classes.length < 2 ? null : classes.map((entry) => <CapacityRow key={entry.class} name={entry.class} total={entry.total_bytes} used={entry.used_bytes} ratios={ratios} />)}
      <p className={`${styles.prose} ${styles.muted}`}>
        {`${capacity.data_bytes === undefined ? '' : `Clients store ${formatBytes(capacity.data_bytes)}; copies and chunks take the rest. `}The fullest OSD, not the total, decides when writes stop.`}
      </p>
    </div>
  );
}

function Recovery({ cluster }: { readonly cluster: ClusterBody }) {
  const { recovery } = cluster;
  if (recovery === undefined) return <p className={styles.prose}>The recovery state was not read.</p>;
  const { degraded_ratio: degraded, misplaced_ratio: misplaced, unfound_objects: unfound, events, rates } = recovery;
  const still = (degraded ?? 0) === 0 && (misplaced ?? 0) === 0 && (unfound ?? 0) === 0 && events.length === 0;
  if (still) return <div className={styles.pad}><Status role="healthy">No data is moving and nothing is missing</Status></div>;
  return (
    <div className={styles.pad}>
      <StatStrip
        label="Recovery"
        items={[
          { label: 'Missing copies', value: degraded === undefined ? 'None reported' : formatPercent(100 * degraded), ...(degraded !== undefined && degraded > 0 ? { tone: 'warning' as const } : {}), ...(recovery.degraded_objects === undefined ? {} : { note: `${formatCount(recovery.degraded_objects)} object copies` }) },
          { label: 'In the wrong place', value: misplaced === undefined ? 'None reported' : formatPercent(100 * misplaced), ...(recovery.misplaced_objects === undefined ? {} : { note: `${formatCount(recovery.misplaced_objects)} object copies` }) },
          { label: 'Speed', value: rateWords(rates.bytes_sec, 'bytes'), ...(rates.objects_sec === undefined ? {} : { note: `${formatCount(rates.objects_sec)} objects/s` }) },
        ]}
      />
      {unfound === undefined || unfound === 0 ? null : <Notice tone="error">{`${counted(unfound, 'object')} ${unfound === 1 ? 'has' : 'have'} no known copy.`}</Notice>}
      {events.map((event) => (
        <div key={event.id} className={styles.stepBody}>
          <span>{eventWords(event.message)}</span>
          <ProgressBar label={eventWords(event.message)} value={Math.min(Math.max(event.progress, 0), 1) * 100} valueText={formatPercent(100 * Math.min(Math.max(event.progress, 0), 1))} />
        </div>
      ))}
    </div>
  );
}

/** The message of a progress event, without the bar that Ceph draws in it with characters. */
export const eventWords = (message: string): string => message.replace(/\s*\[[=.]*\]/, '');

const partColumns: ReadonlyArray<DataTableColumn<PartBody>> = [
  { id: 'part', header: 'Part', fit: 'id', cell: (part) => partName(part.part), sortKey: (part) => partName(part.part) },
  { id: 'state', header: 'State', fit: 'fixed', width: 120, cell: (part) => <CellView cell={{ kind: 'status', label: PART_LABEL[part.state], role: PART_ROLE[part.state] }} />, sortKey: (part) => PART_LABEL[part.state] },
  { id: 'age', header: 'Data from', fit: 'fixed', width: 96, cell: (part) => (part.data_at === undefined ? <CellView cell={{ kind: 'none', reason: 'There is no data' }} /> : <CellView cell={{ kind: 'age', at: Date.parse(part.data_at) }} />) },
  { id: 'why', header: 'What it means', fit: 'flex', cell: (part) => (part.state === 'ok' ? <CellView cell={{ kind: 'none', reason: 'Nothing to say' }} /> : <CellView cell={{ kind: 'text', text: partWords(part), tip: partWords(part) }} />) },
];

function Parts({ cluster }: { readonly cluster: ClusterBody }) {
  const unread = unreadParts(cluster);
  const [all, setAll] = useState(false);
  const rows = all ? cluster.parts : unread;
  return (
    <SectionCard
      title="What was read"
      meta={unread.length === 0 ? `All ${cluster.parts.length} parts are fresh` : `${unread.length} of ${cluster.parts.length} parts are not fresh`}
      actions={<Button size="row" variant="ghost" onClick={() => setAll((now) => !now)} aria-expanded={all}>{all ? 'Show less' : 'Show every part'}</Button>}
    >
      {rows.length === 0 ? null : <DataTable label="Parts of the cluster" rows={rows} getRowKey={(part) => part.part} columns={partColumns} maxHeight={480} />}
    </SectionCard>
  );
}

function Overview({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route } = context;
  const read = useCluster(plugin, route.connection);
  const { cluster, connection } = read;
  const next = useAnswer<NextActions>(connection, ACTIONS.nextActions, {});
  const [every, setEvery] = useState(false);
  const urgent = useMemo(() => (next.data?.actions ?? []).filter((action) => !action.muted), [next.data]);
  const muted = useMemo(() => (next.data?.actions ?? []).filter((action) => action.muted), [next.data]);
  const states = useMemo(() => [...(cluster?.pg_states ?? [])].sort((a, b) => b.count - a.count), [cluster]);

  let body;
  if (read.failure !== undefined) {
    body = <EmptyState icon="octagon-x" title="The cluster could not be read" hint={read.failure} action={{ label: 'Retry', onSelect: read.retry }} />;
  } else if (cluster === undefined) {
    body = <EmptyState icon="loader" title="Reading the cluster" />;
  } else {
    const lost = connectionWords(cluster);
    const shown = every ? [...urgent, ...muted] : urgent.slice(0, FIRST_ACTIONS);
    const hidden = urgent.length + muted.length - shown.length;
    body = (
      <Stack gap={12}>
        {lost === undefined ? null : <Notice tone="warning">{lost}</Notice>}
        <StatStrip label="Cluster" items={countItems(cluster)} />
        <SectionCard
          title="Next actions"
          count={next.data === undefined ? undefined : urgent.length}
          meta="Commands are text to copy; nothing here changes the cluster"
          actions={hidden > 0 || every ? <Button size="row" variant="ghost" onClick={() => setEvery((now) => !now)} aria-expanded={every}>{every ? 'Show fewer' : `Show ${hidden} more`}</Button> : undefined}
        >
          <Answered answer={next} what="Next actions">
            {() => (urgent.length === 0 && shown.length === 0 ? <div className={styles.pad}><Status role="healthy">Nothing needs an action</Status></div> : <ActionList label="Next actions" actions={shown} />)}
          </Answered>
        </SectionCard>
        <SectionGrid
          sections={[
            { id: 'capacity', content: <SectionCard title="Capacity"><Capacity cluster={cluster} /></SectionCard> },
            { id: 'recovery', content: <SectionCard title="Recovery"><Recovery cluster={cluster} /></SectionCard> },
            { id: 'io', content: <SectionCard title="Client I/O"><div className={styles.pad}><StatStrip label="Client I/O" columns={2} items={ioItems(cluster)} /></div></SectionCard> },
            {
              id: 'pgs',
              content: (
                <SectionCard title="Placement groups" count={states.length === 0 ? undefined : states.reduce((sum, state) => sum + state.count, 0)}>
                  {states.length === 0 ? (
                    <div className={styles.pad}>The states were not read.</div>
                  ) : (
                    <ListRows label="States of the placement groups" rows={states.slice(0, 8).map((state) => ({ id: state.state, title: state.state.replaceAll('+', ' + '), meta: formatCount(state.count) }))} />
                  )}
                </SectionCard>
              ),
            },
          ]}
        />
        <Parts cluster={cluster} />
      </Stack>
    );
  }

  return (
    <ViewFrame
      label="Ceph overview"
      header={
        <PageHeader
          title={TITLE}
          subtitle={connection.name ?? PLUGIN_NAME}
          tile={TILE}
          {...(cluster === undefined ? {} : { state: healthState(cluster), note: healthLine(cluster, urgent.filter((action) => action.severity !== 'info').length) })}
          facts={[
            ...(cluster === undefined || cluster.release.name === '' ? [] : [{ text: `Ceph ${cluster.release.name.charAt(0).toUpperCase()}${cluster.release.name.slice(1)}${cluster.release.mixed ? ' (upgrading)' : ''}` }]),
            ...(cluster === undefined ? [] : [{ text: cluster.fsid, mono: true }]),
          ]}
        />
      }
    >
      {body}
    </ViewFrame>
  );
}

/** The page a connection opens: the health of the cluster in one line, what to do next, what it holds, and what could not be read. */
export const overviewPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'layout-template', layout: 'frame', Body: Overview } satisfies CustomPageV1;

export { OVERVIEW_PAGE };
