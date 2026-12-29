import { Button, CellView, DataTable, EmptyState, Link, ListRows, Meter, Notice, PageHeader, ProgressBar, SectionCard, SectionGrid, StatStrip, Stack, Status, ViewFrame, type DataTableColumn, type MeterMark, type PageHeaderState, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { jsonToValue, runAction } from '@omniviewdev/runtime/ui/v2';
import { useMemo, useState } from 'react';

import { NO_VALUE, counted, formatBytes, formatCount, formatPercent, isUpdating, partLabel, partName, partRole, partWords, rateWords, timeWords, unreadParts, type AnswerData, type ClusterBody, type NextAction, type NextActions, type PartBody, type Ratios } from '../ceph';
import { useAnswer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useRecords } from '../data/useRecords';
import { ACCEPT_ACTIONS, ACTIONS, CLUSTER_TYPE, OVERVIEW_PAGE } from '../ids';
import { ageOf, isSettled, partOf, pendingParts, type Trouble } from '../model/freshness';
import { stoppedOf } from '../model/stopped';
import { AcceptedRisks } from '../parts/AcceptedRisks';
import { AcceptSheet } from '../parts/AcceptSheet';
import { ActionList } from '../parts/ActionList';
import { ChangesCard } from '../parts/ChangesCard';
import { sshLink } from '../links';
import { Aged, Banner, Paused } from '../parts/Banner';
import { OSDS } from '../kinds/osds';
import { PGS, pgRole } from '../kinds/pgs';
import { NotOpen } from '../parts/NotOpen';
import styles from '../parts/parts.module.css';
import { Answered } from '../parts/Shared';
import { nodeFact, SSHCard } from '../parts/SSHCard';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Overview';

/** The next actions that are shown before a person asks for the rest. */
const FIRST_ACTIONS = 5;

/** The time of the health that is shown, when it is not that of now. */
const oldHealth = (cluster: ClusterBody): string | undefined => {
  const status = partOf(cluster, 'status');
  return cluster.connection.state === 'ok' && status?.state === 'ok' ? undefined : (timeWords(status?.data_at) ?? 'an unknown time');
};

/** The health of the cluster as its header says it. A health that was not read, or that is old, is not "Healthy". */
export function healthState(cluster: ClusterBody): PageHeaderState {
  if (cluster.health !== undefined && oldHealth(cluster) !== undefined) return { label: 'Health not known now', role: 'attention' };
  switch (cluster.health?.status) {
    case 'HEALTH_OK': {
      // The check of Ceph for its flags can be muted: a cluster that serves nothing is not healthy.
      const stopped = stoppedOf(cluster.flags);
      return stopped === undefined ? { label: 'Healthy', role: 'healthy' } : { label: stopped.now, role: 'error' };
    }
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
  const at = oldHealth(cluster);
  const when = at === undefined ? '' : `At ${at}: `;
  const waiting = pendingParts(cluster).length === 0 ? '' : ' Parts of the cluster are still being read.';
  const raised = checks.filter((check) => !check.muted);
  const muted = checks.length - raised.length;
  const tail = muted === 0 ? '' : ` ${counted(muted, 'check')} ${muted === 1 ? 'is' : 'are'} muted.`;
  // A cluster that Ceph calls healthy can still lose data with one host: the line says so, because the state beside it does not.
  if (raised.length === 0) return `${when}Ceph ${at === undefined ? 'raises' : 'raised'} no health check${found === 0 ? '' : `, but the analysis found ${counted(found, 'risk')}`}.${tail}${waiting}`;
  const order = [...raised].sort((a, b) => Number(b.severity === 'HEALTH_ERR') - Number(a.severity === 'HEALTH_ERR'));
  const first = order.slice(0, 3).map((check) => check.message);
  return `${when}${first.join('; ')}${order.length > 3 ? `; and ${order.length - 3} more` : ''}.${tail}${waiting}`;
}

/** What stands for a count whose part has no data: that it is on its way, or why it is not there. */
const noCount = (cluster: ClusterBody, part: string): string => {
  const state = partOf(cluster, part)?.state;
  return state === undefined || state === 'ok' || state === 'stale' ? 'Not reported' : NO_VALUE[state];
};

export const countItems = (cluster: ClusterBody): readonly StatItem[] => {
  const { osds, pools, problem_pgs: problems, mons, mgrs } = cluster.counts;
  return [
    osds === undefined ? { label: 'OSDs up', value: noCount(cluster, 'osdmap') } : { label: 'OSDs up', value: `${osds.up} / ${osds.total}`, ...(osds.up < osds.total ? { tone: 'error' as const, note: `${osds.total - osds.up} down` } : {}) },
    osds === undefined ? { label: 'OSDs in', value: noCount(cluster, 'osdmap') } : { label: 'OSDs in', value: `${osds.in} / ${osds.total}`, ...(osds.in < osds.total ? { tone: 'warning' as const, note: `${osds.total - osds.in} out` } : {}) },
    problems === undefined
      ? { label: 'PGs with problems', value: noCount(cluster, 'pgs') }
      : { label: 'PGs with problems', value: formatCount(problems.total), ...(problems.total > 0 ? { tone: 'warning' as const } : {}), ...(problems.truncated ? { note: 'The list holds only the first of them' } : {}) },
    { label: 'Pools', value: pools ?? noCount(cluster, 'osdmap') },
    mons === undefined
      ? { label: 'Monitors in quorum', value: noCount(cluster, 'mons') }
      : mons.in_quorum === undefined
        ? { label: 'Monitors', value: mons.total, note: 'Quorum not reported' }
        : { label: 'Monitors in quorum', value: `${mons.in_quorum} / ${mons.total}`, ...(mons.in_quorum < mons.total ? { tone: 'warning' as const } : {}) },
    { label: 'Managers', value: mgrs ?? noCount(cluster, 'mgrs'), ...(cluster.manager?.state === 'none' ? { tone: 'error' as const, note: 'None is active' } : {}) },
  ];
};

/** The lists that hold what is wrong, each by what is in it. Every list opens with what needs a person first, so a link to it is the filter. */
export function problemLinks(cluster: ClusterBody): ReadonlyArray<{ readonly page: string; readonly text: string }> {
  const { osds, problem_pgs: problems } = cluster.counts;
  const down = osds === undefined ? 0 : osds.total - osds.up;
  const out = osds === undefined ? 0 : osds.total - osds.in;
  return [
    ...(down + out === 0 ? [] : [{ page: OSDS.listPage, text: `OSDs: ${[...(down === 0 ? [] : [`${formatCount(down)} down`]), ...(out === 0 ? [] : [`${formatCount(out)} out`])].join(', ')}` }]),
    ...((problems?.total ?? 0) === 0 ? [] : [{ page: PGS.listPage, text: counted(problems!.total, 'placement group with a problem', 'placement groups with problems') }]),
  ];
}

function ProblemLinks({ cluster }: { readonly cluster: ClusterBody }) {
  const links = problemLinks(cluster);
  if (links.length === 0) return null;
  return (
    <div className={styles.subjects}>
      <span className={styles.muted}>Lists that start with the worst:</span>
      {links.map(({ page, text }) => <Link key={page} to={{ page }}>{text}</Link>)}
    </div>
  );
}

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

/**
 * That nothing moves and nothing is missing, or undefined when something does. Ceph leaves out the counts that are zero, so they say nothing by themselves: the states of the placement groups must be there, and all of them good.
 */
export function stillTold(cluster: ClusterBody, trouble: Trouble | undefined): { readonly label: string; readonly role: 'healthy' | 'info' } | undefined {
  const { recovery, pg_states: states = [], counts } = cluster;
  if (recovery === undefined || (recovery.degraded_ratio ?? 0) > 0 || (recovery.misplaced_ratio ?? 0) > 0 || (recovery.unfound_objects ?? 0) > 0 || recovery.events.length > 0) return undefined;
  const pgs = states.reduce((sum, state) => sum + state.count, 0);
  if (pgs === 0) return { label: counts.pools === 0 ? 'There is no pool, so there is nothing to rebuild' : 'Not known: the states of the placement groups are not reported', role: 'info' };
  if (states.some((state) => pgRole(state.state) !== 'healthy')) return undefined;
  return trouble === undefined ? { label: 'No data is moving and nothing is missing', role: 'healthy' } : { label: 'No data was moving and nothing was missing, by old data', role: 'info' };
}

function Recovery({ cluster, trouble }: { readonly cluster: ClusterBody; readonly trouble: Trouble | undefined }) {
  const { recovery } = cluster;
  if (recovery === undefined) return <p className={styles.prose}>The recovery state was not read.</p>;
  const { degraded_ratio: degraded, misplaced_ratio: misplaced, unfound_objects: unfound, events, rates } = recovery;
  const still = stillTold(cluster, trouble);
  if (still !== undefined) return <div className={styles.pad}><Status role={still.role}>{still.label}</Status></div>;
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
  { id: 'state', header: 'State', fit: 'fixed', width: 120, cell: (part) => <CellView cell={{ kind: 'status', label: partLabel(part), role: partRole(part) }} />, sortKey: (part) => partLabel(part) },
  { id: 'age', header: 'Data from', fit: 'fixed', width: 96, cell: (part) => (part.state === 'ok' || (isUpdating(part) && part.data_at === undefined) ? 'Current' : part.data_at === undefined ? <CellView cell={{ kind: 'none', reason: 'There is no data' }} /> : <CellView cell={{ kind: 'age', at: Date.parse(part.data_at) }} />) },
  { id: 'why', header: 'What it means', fit: 'flex', cell: (part) => (part.state === 'ok' ? <CellView cell={{ kind: 'none', reason: 'Nothing to say' }} /> : <CellView cell={{ kind: 'text', text: partWords(part), tip: partWords(part) }} />) },
];

/** How many of the parts are fresh, with those that are still on their way apart from the others. */
export function partsLine(cluster: ClusterBody): string {
  const waiting = pendingParts(cluster).length;
  const renewed = cluster.parts.filter(isUpdating).length;
  const others = unreadParts(cluster).length - waiting - renewed;
  const all = cluster.parts.length;
  const verb = (count: number): string => (count === 1 ? 'is' : 'are');
  if (waiting + others === 0) return renewed === 0 ? `All ${all} parts are fresh` : `${renewed} of ${all} parts ${verb(renewed)} being updated, the others are fresh${cluster.restless === true ? ': the cluster keeps changing' : ''}`;
  const line = [...(waiting === 0 ? [] : [`${waiting} of ${all} parts ${verb(waiting)} not read yet`]), ...(others === 0 ? [] : [`${others}${waiting === 0 ? ` of ${all} parts` : ''} ${verb(others)} not fresh`])];
  return line.join(', ');
}

function Parts({ cluster }: { readonly cluster: ClusterBody }) {
  const unread = unreadParts(cluster).filter((part) => !isUpdating(part));
  const [all, setAll] = useState(false);
  const rows = all ? cluster.parts : unread;
  return (
    <SectionCard
      title="What was read"
      meta={partsLine(cluster)}
      actions={<Button size="row" variant="ghost" onClick={() => setAll((now) => !now)} aria-expanded={all}>{all ? 'Show less' : 'Show every part'}</Button>}
    >
      {rows.length === 0 ? null : <DataTable label="Parts of the cluster" rows={rows} getRowKey={(part) => part.part} columns={partColumns} maxHeight={480} />}
    </SectionCard>
  );
}

/** What stands under "Next actions" when there is none: good only when everything that they are made from is there and current. */
export function noActions(cluster: ClusterBody, trouble: Trouble | undefined, data: AnswerData | undefined): { readonly label: string; readonly role: 'healthy' | 'info' } {
  if (trouble !== undefined || data?.connection.state !== undefined && data.connection.state !== 'ok') return { label: `Nothing needed an action when the data was read${timeWords(data?.oldest_at) === undefined ? '' : `, at ${timeWords(data?.oldest_at)} or later`}. What is needed now is not known`, role: 'info' };
  const waiting = pendingParts(cluster).length;
  if (waiting > 0) return { label: `Nothing so far: ${counted(waiting, 'part')} of the cluster ${waiting === 1 ? 'is' : 'are'} not read yet`, role: 'info' };
  const missing = unreadParts(cluster).filter((part) => part.state !== 'unsupported' && !isUpdating(part));
  if (missing.length > 0) return { label: `Nothing in what was read needs an action. Not in it: ${missing.map((part) => partName(part.part)).join(', ')}`, role: 'info' };
  const age = ageOf(data, cluster);
  if (age?.kind === 'old') return { label: `Nothing in the last answer needs an action, but it is old: ${age.text}`, role: 'info' };
  if (age?.kind === 'updating' || cluster.parts.some(isUpdating)) return { label: 'Nothing in what was read needs an action. Newer data is on its way', role: 'info' };
  return { label: 'Nothing needs an action', role: 'healthy' };
}

function Overview({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route } = context;
  const read = useCluster(plugin, route.connection);
  const { cluster, connection, trouble } = read;
  const next = useAnswer<NextActions>(connection, ACTIONS.nextActions, {});
  const [every, setEvery] = useState(false);
  const [asked, setAsked] = useState<NextAction>();
  const reference = useRecords(connection, CLUSTER_TYPE).records[0]?.record.reference;
  /** Runs an action of the accepted risks and reads the next actions again; answers why it failed. */
  const change = async (action: string, input: Readonly<Record<string, string>>): Promise<string | undefined> => {
    if (reference === undefined || connection.connection === undefined) return 'The cluster is not read yet.';
    const outcome = await runAction({ pluginID: plugin, request: { route: { connection: connection.connection }, reference, action, input: jsonToValue(input) }, reviewed: true });
    if (outcome.status === 'ok') {
      next.retry();
      return undefined;
    }
    return outcome.status === 'error' ? outcome.message : 'Omniview did not run it.';
  };
  const urgent = useMemo(() => (next.data?.actions ?? []).filter((action) => !action.muted), [next.data]);
  const muted = useMemo(() => (next.data?.actions ?? []).filter((action) => action.muted), [next.data]);
  const states = useMemo(() => [...(cluster?.pg_states ?? [])].sort((a, b) => b.count - a.count), [cluster]);

  let body;
  if (connection.status === 'failed' && cluster === undefined) {
    body = <NotOpen connection={connection} openPage={context.openPage} />;
  } else if (read.failure !== undefined) {
    body = trouble === undefined ? <EmptyState icon="octagon-x" title="The cluster could not be read" hint={read.failure} action={{ label: 'Retry', onSelect: read.retry }} /> : <Stack gap={12}><Banner trouble={trouble} /><EmptyState icon="octagon-x" title="Nothing is shown" action={{ label: 'Retry', onSelect: read.retry }} /></Stack>;
  } else if (cluster === undefined) {
    body = <EmptyState icon="loader" title="Reading the cluster" />;
  } else {
    const shown = every ? [...urgent, ...muted] : urgent.slice(0, FIRST_ACTIONS);
    const age = ageOf(next.data?.data, cluster);
    const id = connection.connection;
    const { openPage } = context;
    const ssh = id === undefined || openPage === undefined ? undefined : () => openPage(sshLink(id));
    const hidden = urgent.length + muted.length - shown.length;
    body = (
      <Stack gap={12}>
        <Paused cluster={cluster} />
        <Banner trouble={trouble} />
        {cluster.transport !== undefined && cluster.transport.state !== 'connected' ? <SSHCard transport={cluster.transport} onOpen={ssh} /> : null}
        <StatStrip label="Cluster" items={countItems(cluster)} />
        <ProblemLinks cluster={cluster} />
        {id === undefined ? null : <ChangesCard connection={connection} cluster={cluster} reference={read.reference} />}
        <SectionCard
          title="Next actions"
          count={next.data === undefined ? undefined : urgent.length}
          meta={age?.kind === 'updating' ? `${age.label}: ${age.text}` : 'Commands are text to copy; nothing here changes the cluster'}
          actions={hidden > 0 || every ? <Button size="row" variant="ghost" onClick={() => setEvery((now) => !now)} aria-expanded={every}>{every ? 'Show fewer' : `Show ${hidden} more`}</Button> : undefined}
        >
          <Answered answer={next} cluster={cluster} aged={false} what="Next actions">
            {(data) => (urgent.length === 0 && shown.length === 0 ? <div className={styles.pad}><Status role={noActions(cluster, trouble, data.data).role}>{noActions(cluster, trouble, data.data).label}</Status></div> : <>{isSettled(age) ? null : <div className={styles.pad}><Aged data={data.data} cluster={cluster} /></div>}<ActionList label="Next actions" actions={shown} onAccept={setAsked} /></>)}
          </Answered>
          {next.data === undefined ? null : <AcceptedRisks accepted={next.data.accepted} problem={next.data.accepted_problem} run={(command, key) => change(command === 'stop' ? ACCEPT_ACTIONS.stop : ACCEPT_ACTIONS.confirm, { key })} />}
        </SectionCard>
        <SectionGrid
          sections={[
            { id: 'capacity', content: <SectionCard title="Capacity"><Capacity cluster={cluster} /></SectionCard> },
            { id: 'recovery', content: <SectionCard title="Recovery"><Recovery cluster={cluster} trouble={trouble} /></SectionCard> },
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
            ...(cluster.transport?.state === 'connected' ? [{ id: 'ssh', content: <SSHCard transport={cluster.transport} onOpen={ssh} /> }] : []),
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
            ...(cluster?.transport === undefined ? [] : [{ text: nodeFact(cluster.transport) }]),
            ...(cluster === undefined ? [] : [{ text: cluster.fsid, mono: true }]),
          ]}
        />
      }
    >
      {body}
      {asked === undefined ? null : <AcceptSheet action={asked} onClose={() => setAsked(undefined)} accept={(scope, note) => change(ACCEPT_ACTIONS.accept, { risk: asked.id, scope, ...(note === '' ? {} : { note }) })} />}
    </ViewFrame>
  );
}

/** The page a connection opens: the health of the cluster in one line, what to do next, what it holds, and what could not be read. */
export const overviewPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'layout-template', layout: 'frame', Body: Overview } satisfies CustomPageV1;

export { OVERVIEW_PAGE };
