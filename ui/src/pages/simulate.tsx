import { Button, CellView, Chip, DataTable, EmptyState, Link, Meter, Notice, PageHeader, SearchField, SectionCard, SegmentedControl, Stack, StatStrip, Status, ViewFrame, type DataTableColumn, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo, useState } from 'react';

import { counted, formatBytes, formatCount, formatPercent, pluralOf, type ClusterBody, type LossMode, type LossReport, type OSDFill, type PoolLoss, type Ratios, type Shelf, type ShelfHost, type Shelves } from '../ceph';
import { useAnswer, type Answer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useShelves } from '../data/useShelves';
import { useCrush } from '../data/useCrush';
import { ACTIONS, SIMULATE_PAGE } from '../ids';
import { osdLink, pgLink, poolLink } from '../links';
import { LEVEL_WORDS, membersState, noUseWord, osdState, usedPercent, type CrushModel, type CrushNode } from '../model/crush';
import { chosenOf, headline, isLossMode, leftIn, needWords, poolVerdict, recoversTold, type Chosen, type Gaps } from '../model/loss';
import { ageOf, isSettled } from '../model/freshness';
import { brokerWords, hostState, namesOf, physicalGroups } from '../model/shelves';
import { levelName, uncertainWords } from '../model/protection';
import styles from '../parts/parts.module.css';
import { sentence } from '../parts/ReasonList';
import { stoppedOf, type Stopped } from '../model/stopped';
import { Banner, Paused } from '../parts/Banner';
import { NotOpen } from '../parts/NotOpen';
import { Answered, answerWords, Trust } from '../parts/Shared';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Failure simulator';

/** The most OSDs that are sent one by one. A larger set is chosen by its hosts or racks. */
const MAX_OSDS = 1000;

const MODES: Readonly<Record<LossMode, string>> = {
  outage: 'The OSDs go away and return with their data before Ceph marks them out (after 10 minutes, unless mon_osd_down_out_interval says otherwise): a restart, a cable, a power cut. No data is lost.',
  permanent: 'The disks are lost. Once the OSDs are marked out, Ceph rebuilds their data on the others. A server that fails is not this: its disks can still be good, in the server or in a shelf that another host can reach.',
};

/** An estimated size. */
const about = (size: number): string => (size === 0 ? '0 B' : `~${formatBytes(size)}`);

type Target = { readonly key: string; readonly node: CrushNode };

/** The levels that CRUSH does not know: the shelves the broker found, and the disks behind each host. Their keys are no CRUSH type name. */
const SHELF_LEVEL = 'physical:shelf';
const BEHIND_LEVEL = 'physical:behind';
const NO_PARAMS = {};

const LEVEL_LABELS: Readonly<Record<string, string>> = { [SHELF_LEVEL]: 'Shelves', [BEHIND_LEVEL]: 'Disks of hosts', shelf: 'Shelves in CRUSH' };

/** How many OSDs may be lost too, because where their disks are is not known. */
const maybeCell = (count: number): string => (count === 0 ? '' : formatCount(count));

/** `anywhere` counts the OSDs that may be in every shelf. */
const shelfColumns = (anywhere: number): ReadonlyArray<DataTableColumn<Shelf>> => [
  { id: 'name', header: 'Shelf', fit: 'id', cell: (shelf) => shelf.name, sortKey: (shelf) => shelf.name, text: (shelf) => shelf.name },
  { id: 'osds', header: 'OSDs', fit: 'fixed', width: 64, align: 'end', cell: (shelf) => shelf.osds.length, sortKey: (shelf) => shelf.osds.length, sortKind: 'number' },
  { id: 'unplaced', header: 'Not placed', fit: 'fixed', width: 84, align: 'end', cell: (shelf) => maybeCell(shelf.unplaced.length + anywhere) },
  { id: 'hosts', header: 'Reached by', fit: 'flex', cell: (shelf) => shelf.hosts.join(', '), text: (shelf) => shelf.hosts.join(', ') },
];

const behindColumns = (anywhere: number): ReadonlyArray<DataTableColumn<ShelfHost>> => [
  { id: 'name', header: 'Host', fit: 'id', cell: (host) => host.name, sortKey: (host) => host.name, text: (host) => host.name },
  {
    id: 'state', header: 'Drives', fit: 'fixed', width: 128,
    cell: (host) => {
      const state = hostState(host);
      return <Status role={state.role}>{state.label}</Status>;
    },
  },
  { id: 'osds', header: 'OSDs', fit: 'fixed', width: 64, align: 'end', cell: (host) => (host.state === 'read' ? host.behind.length : ''), sortKey: (host) => host.behind.length, sortKind: 'number' },
  { id: 'unplaced', header: 'Not placed', fit: 'fixed', width: 84, align: 'end', cell: (host) => (host.state === 'read' ? maybeCell(host.behind_unplaced.length + anywhere) : '') },
];

/** The shelves, or the hosts whose disks can be lost, to choose from; or why there are none. */
function PhysicalTable({ at, answer, chosen, write }: { readonly at: string; readonly answer: Answer<Shelves>; readonly chosen: Chosen; readonly write: (next: Chosen) => void }) {
  const data = answer.data;
  if (data === undefined) {
    return answer.state === 'failed' ? <EmptyState compact icon="octagon-x" title="The shelves could not be read" hint={answerWords(answer, 'This cluster does not have it.')} action={{ label: 'Retry', onSelect: answer.retry }} /> : <EmptyState compact icon="loader" title="Reading the shelves" />;
  }
  const off = brokerWords(data);
  if (off !== undefined) return <EmptyState compact icon="server" title={off.title} hint={off.hint} />;
  if (at === SHELF_LEVEL) {
    const toggle = (shelf: Shelf) => {
      const shelves = new Set(chosen.shelves);
      if (!shelves.delete(shelf.id)) shelves.add(shelf.id);
      write({ ...chosen, shelves });
    };
    if (data.shelves.length === 0) return <EmptyState compact icon="server" title="No shelf is known" hint="The hosts that were read report no enclosure." />;
    return (
      <DataTable
        label="Shelves that can fail"
        rows={data.shelves}
        getRowKey={(shelf) => shelf.id}
        columns={shelfColumns(data.anywhere.length)}
        selection={{ selected: chosen.shelves, onToggle: toggle, label: (shelf) => `Simulate the loss of ${shelf.name}` }}
        onRowActivate={toggle}
      />
    );
  }
  const toggle = (host: ShelfHost) => {
    const behind = new Set(chosen.behind);
    if (!behind.delete(host.name)) behind.add(host.name);
    write({ ...chosen, behind });
  };
  return (
    <DataTable
      label="Hosts whose disks can be lost"
      rows={data.hosts}
      getRowKey={(host) => host.name}
      columns={behindColumns(data.anywhere.length)}
      selection={{ selected: chosen.behind, onToggle: toggle, label: (host) => `Simulate the loss of the disks behind ${host.name}` }}
      onRowActivate={toggle}
    />
  );
}

const columnsOf = (osds: boolean): ReadonlyArray<DataTableColumn<Target>> => [
  { id: 'name', header: 'Name', fit: 'id', cell: ({ node }) => node.name, sortKey: ({ node }) => node.name, text: ({ node }) => node.name },
  {
    id: 'state', header: 'State', fit: 'fixed', width: 132,
    cell: ({ node }) => {
      if (node.osd !== undefined) {
        const state = osdState(node.osd);
        return <CellView cell={{ kind: 'status', ...state }} />;
      }
      return <CellView cell={{ kind: 'status', ...membersState(node.osds) }} />;
    },
  },
  { id: 'osds', header: osds ? 'Class' : 'OSDs', fit: 'fixed', width: 64, align: 'end', cell: ({ node }) => (node.osd === undefined ? node.osds.length : (node.osd.class ?? '')), sortKey: ({ node }) => (node.osd === undefined ? node.osds.length : undefined), sortKind: 'number' },
  { id: 'place', header: 'In', fit: 'flex', cell: ({ node }) => node.path[node.path.length - 1] ?? '', sortKey: ({ node }) => node.path[node.path.length - 1], text: ({ node }) => node.path[node.path.length - 1] ?? '' },
  {
    id: 'used', header: 'Used', fit: 'fixed', width: 88, align: 'end',
    cell: ({ node }) => {
      const percent = usedPercent(node);
      return percent === undefined ? noUseWord(node) : formatPercent(percent);
    },
    sortKey: ({ node }) => usedPercent(node), sortKind: 'number',
  },
];
const BUCKET_COLUMNS = columnsOf(false);
const OSD_COLUMNS = columnsOf(true);

/** Why a result is not there or not certain. */
function tipOf(pool: PoolLoss): { readonly tip?: string } {
  if (pool.error !== undefined) return { tip: pool.error };
  const bare = pool.uncertain_all_lost === 0 ? '' : ` Without these disks, nothing shows that the data of ${formatCount(pool.uncertain_all_lost)} of them is complete.`;
  const waits = pool.down_may_need === undefined ? '' : ` ${needWords(pool.down_may_need.pgs, pool.down_may_need.osds)}.`;
  if (pool.uncertain > 0 || pool.verdict === 'uncertain' || pool.availability_error !== undefined) return { tip: `${uncertainWords(pool)}.${bare}${waits}` };
  return pool.approximate_reason === undefined ? {} : { tip: `Approximate: ${pool.approximate_reason}.` };
}

function poolColumns(mode: LossMode, uncertain: boolean, verified: boolean, stopped: Stopped | undefined, gaps: Gaps): ReadonlyArray<DataTableColumn<PoolLoss>> {
  const number = (id: string, header: string, width: number, value: (pool: PoolLoss) => number): DataTableColumn<PoolLoss> => ({
    id, header, fit: 'fixed', width, align: 'end', cell: (pool) => (pool.error === undefined ? formatCount(value(pool)) : <CellView cell={{ kind: 'none', reason: pool.error }} />), sortKey: value, sortKind: 'number',
  });
  return [
    { id: 'pool', header: 'Pool', fit: 'id', cell: (pool) => <Link to={poolLink(pool.name)}>{pool.name}</Link>, sortKey: (pool) => pool.name, text: (pool) => pool.name },
    { id: 'result', header: 'Result', fit: 'fixed', width: verified && stopped === undefined ? 196 : 268, cell: (pool) => <CellView cell={{ kind: 'status', ...poolVerdict(pool, mode, stopped, gaps), ...tipOf(pool) }} />, sortKey: (pool) => (pool.pgs_lose_data + pool.uncertain_all_lost + (pool.down_may_need?.pgs ?? 0)) * 1e6 + pool.pgs_lose_availability, sortKind: 'number' },
    number('pgs', 'PGs', 64, (pool) => pool.pgs),
    number('continue', stopped === undefined ? 'With I/O' : 'At min_size', 80, (pool) => pool.pgs_continue),
    number('stop', stopped === undefined ? 'I/O stops' : 'Below it', 72, (pool) => pool.pgs_lose_availability),
    ...(mode === 'permanent' ? [number('lost', 'Data lost', 72, (pool) => pool.pgs_lose_data)] : []),
    ...(uncertain ? [number('uncertain', 'Uncertain', 72, (pool) => pool.uncertain)] : []),
    // Beside the doubt there is no room for them.
    ...(uncertain && !verified ? [] : [{
      id: 'examples', header: 'Examples', fit: 'flex' as const,
      cell: (pool: PoolLoss) => (pool.examples.length === 0 ? <CellView cell={{ kind: 'none', reason: 'No placement group is hit' }} /> : <span className={styles.examples}>{pool.examples.slice(0, 2).map((id) => <Link key={id} to={pgLink(id)}>{id}</Link>)}</span>),
      text: (pool: PoolLoss) => pool.examples.slice(0, 2).join('   '),
    }]),
  ];
}

const recoveryColumns = (approximate: boolean, missing: string | undefined): ReadonlyArray<DataTableColumn<PoolLoss>> => [
  { id: 'pool', header: 'Pool', fit: 'id', cell: (pool) => <Link to={poolLink(pool.name)}>{pool.name}</Link>, sortKey: (pool) => pool.name, text: (pool) => pool.name },
  {
    id: 'recovers', header: 'Recovers', fit: 'fixed', width: 212,
    cell: (pool) => {
      const { recovery } = pool;
      if (recovery === undefined) return <CellView cell={{ kind: 'none', reason: pool.error ?? 'Not computed' }} />;
      if (pool.uncertain_all_lost > 0) return <CellView cell={{ kind: 'status', label: 'Data can be lost', role: 'error', ...tipOf(pool) }} />;
      if (pool.down_may_need !== undefined) return <CellView cell={{ kind: 'status', label: 'Data may be lost', role: 'error', ...tipOf(pool) }} />;
      if (pool.verdict === 'may_lose_data') return <CellView cell={{ kind: 'status', label: 'Data can be lost', role: 'error', ...tipOf(pool) }} />;
      if (recovery.pgs_short > 0) return <CellView cell={{ kind: 'status', label: pool.pgs_lose_data > 0 ? 'Not fully, data is lost' : 'Not fully', role: 'error', tip: `The rule finds no place for every copy of ${counted(recovery.pgs_short, 'placement group')}` }} />;
      if (recovery.blocked_osds.length > 0) return <CellView cell={{ kind: 'status', label: 'Stops at full OSDs', role: 'error', tip: `${recovery.blocked_osds.map((osd) => `osd.${osd}`).join(', ')}${recovery.blocked_more ? ' and more' : ''} would pass the backfillfull ratio, by the estimated sizes` }} />;
      if (pool.pgs_lose_data > 0) return <CellView cell={{ kind: 'status', label: 'All but the lost data', role: 'error' }} />;
      return <CellView cell={{ kind: 'status', ...recoversTold(pool, approximate, missing) }} />;
    },
  },
  { id: 'short', header: 'PGs short of copies', fit: 'fixed', width: 132, align: 'end', cell: (pool) => (pool.recovery === undefined ? <CellView cell={{ kind: 'none' }} /> : formatCount(pool.recovery.pgs_short)), sortKey: (pool) => pool.recovery?.pgs_short, sortKind: 'number' },
  { id: 'move', header: 'PGs that move', fit: 'fixed', width: 104, align: 'end', cell: (pool) => (pool.recovery === undefined ? <CellView cell={{ kind: 'none' }} /> : formatCount(pool.recovery.pgs_move)), sortKey: (pool) => pool.recovery?.pgs_move, sortKind: 'number' },
  { id: 'bytes', header: 'Data to move', fit: 'fixed', width: 112, align: 'end', cell: (pool) => (pool.recovery?.bytes_move === undefined ? <CellView cell={{ kind: 'none', reason: 'The usage of the pool was not read' }} /> : about(pool.recovery.bytes_move)), sortKey: (pool) => pool.recovery?.bytes_move, sortKind: 'number' },
];

const LEVEL_ROLE = { nearfull: 'attention', backfillfull: 'error', full: 'error' } as const;

function fillColumns(ratios: Ratios | undefined): ReadonlyArray<DataTableColumn<OSDFill>> {
  return [
    { id: 'osd', header: 'OSD', fit: 'id', cell: (fill) => <Link to={osdLink(fill.osd)}>{`osd.${fill.osd}`}</Link>, sortKey: (fill) => fill.osd, sortKind: 'number', text: (fill) => `osd.${fill.osd}` },
    { id: 'host', header: 'Host', fit: 'flex', cell: (fill) => fill.host ?? '', sortKey: (fill) => fill.host, text: (fill) => fill.host ?? '' },
    { id: 'state', header: 'After recovery', fit: 'fixed', width: 210, cell: (fill) => <CellView cell={{ kind: 'status', label: `${LEVEL_WORDS[fill.level]}${fill.before_level === fill.level ? ', as now' : ''}`, role: LEVEL_ROLE[fill.level] }} />, sortKey: (fill) => fill.after, sortKind: 'number' },
    {
      id: 'fill', header: 'Used now and after', fit: 'fixed', width: 260,
      cell: (fill) => (
        <Meter
          label={`Use of osd.${fill.osd}`} size="micro" max={100} valueText={`${formatPercent(fill.before)} to ${formatPercent(fill.after)}`} valueWidth={10}
          parts={[
            { value: Math.min(fill.before, fill.after), label: `Now ${formatPercent(fill.before)}` },
            ...(fill.after > fill.before ? [{ value: fill.after - fill.before, label: `After recovery ${formatPercent(fill.after)}`, tone: 'warning' as const, hatch: true }] : []),
          ]}
          {...(ratios === undefined ? {} : { marks: [{ at: 100 * ratios.backfillfull, label: `Recovery stops at ${formatPercent(100 * ratios.backfillfull)}`, tone: 'error' as const }] })}
        />
      ),
    },
  ];
}

/** Whether the recovery that is shown starts at all: Ceph rebuilds what an OSD held only once the OSD is out. */
function MarkOut({ report }: { readonly report: LossReport }) {
  if (report.recovery === undefined || report.recovery.mark_out.in === 0) return null;
  const { in: count, automatic, reasons, assumed } = report.recovery.mark_out;
  const left = leftIn(report);
  if (left === 0) return <Status role="info">{`Ceph marks these OSDs out by itself${assumed.length === 0 ? '' : ', if its options have their default values'}, and then rebuilds`}</Status>;
  return (
    <div>
      <Notice tone="warning" title={automatic === 0 ? 'Ceph does not start this recovery by itself' : 'Ceph starts only a part of this recovery by itself'}>
        {`It marks ${automatic === 0 ? 'none' : `only ${formatCount(automatic)}`} of the ${counted(count, 'lost OSD')} out. Nothing of ${automatic === 0 ? 'them' : `the other ${formatCount(left)}`} is rebuilt until someone runs “ceph osd out”. The numbers here are those after that.`}
      </Notice>
      {reasons.length + assumed.length === 0 ? null : (
        <ul className={styles.evidence} aria-label="Why Ceph marks the OSDs out or not">
          {reasons.map((reason) => (
            <li key={reason}>{sentence(reason)}</li>
          ))}
          {assumed.map((option) => (
            <li key={option}>{`Assumed: ${option}`}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** What a loss does. Exported for its test. */
export function Result({ report, cluster, others = false }: { readonly report: LossReport; readonly cluster: ClusterBody | undefined; /** Other OSDs may be lost too, and the report leaves them out. */ readonly others?: boolean }) {
  const ratios = cluster?.ratios;
  const stopped = useMemo(() => stoppedOf(cluster?.flags, report.io_stopped), [cluster?.flags, report.io_stopped]);
  const aged = !isSettled(ageOf(report.data, cluster));
  const gaps = useMemo(() => ({ others, aged }), [others, aged]);
  const top = headline(report, stopped, gaps);
  const { recovery } = report;
  const estimated = recovery?.approximate === true || recovery?.sizes_approximate === true;
  const hit = useMemo(() => [...report.pools].sort((a, b) => b.pgs_lose_data - a.pgs_lose_data || b.uncertain_all_lost - a.uncertain_all_lost || (b.down_may_need?.pgs ?? 0) - (a.down_may_need?.pgs ?? 0) || b.pgs_lose_availability - a.pgs_lose_availability || b.pgs_affected - a.pgs_affected || a.name.localeCompare(b.name)), [report.pools]);
  const columns = useMemo(() => poolColumns(report.mode, report.pools.some((pool) => pool.uncertain > 0), report.check.reliability === 'verified' && !others && !aged, stopped, gaps), [report.mode, report.pools, report.check.reliability, stopped, others, aged, gaps]);
  const rebuilt = useMemo(() => recoveryColumns(recovery?.approximate === true || others || aged, recovery?.missing), [recovery?.approximate, recovery?.missing, others, aged]);
  const fills = useMemo(() => fillColumns(ratios), [ratios]);
  const items: readonly StatItem[] =
    recovery === undefined
      ? []
      : [
          { label: 'Data to move', value: recovery.bytes_move === undefined ? 'Not known' : about(recovery.bytes_move), note: counted(recovery.pgs_move, 'placement group') },
          { label: 'PGs short of copies', value: formatCount(recovery.pgs_short), ...(recovery.pgs_short > 0 ? { tone: 'error' as const, note: 'The rule finds too few places' } : {}) },
          { label: 'OSDs near full', value: recovery.missing === undefined ? recovery.nearfull : 'Not known', ...(recovery.nearfull > 0 ? { tone: 'warning' as const } : {}) },
          { label: 'OSDs too full to receive', value: recovery.missing === undefined ? recovery.backfillfull + recovery.full : 'Not known', ...(recovery.backfillfull + recovery.full > 0 ? { tone: 'error' as const, note: 'Recovery stops there' } : {}) },
        ];
  return (
    <>
      <Notice tone={top.tone} title={top.title} live="status">{top.text}</Notice>
      <Trust check={report.check} data={report.data} cluster={cluster} />
      <SectionCard title="Each pool at once" count={report.pools.length} meta={`${counted(report.osds, 'OSD')} away${report.already_down === 0 ? '' : `, ${report.already_down} already down`}`}>
        <DataTable label="Effect on each pool" rows={hit} getRowKey={(pool) => String(pool.pool)} columns={columns} maxHeight={360} />
      </SectionCard>
      {recovery === undefined ? (
        <Notice tone="info">If the OSDs stay away for longer, Ceph can mark them out and rebuild their data. Choose “Lost for good” to see if it does, and what moves then.</Notice>
      ) : (
        <SectionCard title="After recovery" pad>
          <div className={styles.pane}>
            <MarkOut report={report} />
            <StatStrip label="After recovery" items={items} />
            {recovery.sizes_approximate ? (
              <div>
                <Status role="info">Data to move and fill are estimates</Status>
                {recovery.sizes_approximate_reason === undefined ? null : <p className={`${styles.prose} ${styles.muted}`}>{sentence(recovery.sizes_approximate_reason)}</p>}
              </div>
            ) : null}
            {recovery.missing === undefined ? null : <Notice tone="warning">{`The use of the OSDs after recovery is not known: ${recovery.missing}.`}</Notice>}
            <DataTable label="Recovery of each pool" rows={hit} getRowKey={(pool) => String(pool.pool)} columns={rebuilt} maxHeight={360} />
            {recovery.osds.length === 0 ? (
              recovery.missing === undefined ? <Status role={report.check.reliability === 'verified' && !estimated ? 'healthy' : 'info'}>{estimated ? 'By this estimate, no OSD passes a full ratio' : 'No OSD passes a full ratio'}</Status> : null
            ) : (
              <DataTable label="OSDs that pass a full ratio" rows={recovery.osds} getRowKey={(fill) => String(fill.osd)} columns={fills} maxHeight={320} />
            )}
            {recovery.notes.length === 0 ? null : (
              <div>
                <Status role="info">This part is approximate</Status>
                <ul className={styles.evidence} aria-label="Why it is approximate">
                  {recovery.notes.map((note) => (
                    <li key={note}>{note}</li>
                  ))}
                </ul>
              </div>
            )}
            {recovery.truncated ? <p className={`${styles.prose} ${styles.muted}`}>{`The fullest ${recovery.osds.length} OSDs are listed.`}</p> : null}
          </div>
        </SectionCard>
      )}
      <p className={`${styles.prose} ${styles.muted}`}>Monitors, managers and other daemons on the same hosts are not part of this result.</p>
    </>
  );
}

/** The levels a person can choose from: hosts first, then shelves and the disks behind hosts, then the other bucket types from the lowest, then single OSDs. */
function levelsOf(model: CrushModel): readonly string[] {
  const types = model.types.filter((type) => type !== 'root' && type !== 'host');
  return [...(model.types.includes('host') ? ['host'] : []), SHELF_LEVEL, BEHIND_LEVEL, ...types, 'osd'];
}

/** The longest list of names that is kept in the address of the page. A longer choice is kept while the page is open. */
const MAX_PARAM = 1000;

/** The chosen OSDs whose disks may hold other OSDs too, as the page that asks knows it. */
const partialOf = (params: Readonly<Record<string, string>>): readonly number[] => (params.partial ?? '').split(',').filter((part) => /^\d+$/.test(part)).map(Number);

/**
 * What is chosen, and the way to change it. The choice starts from the address of the page and is written back to it, so that Back, a saved window and a link give the same question; an address that something else changed is
 * the new choice.
 */
function useChosen(params: Readonly<Record<string, string>>, setParams: CustomPageContextV1['setParams'], mode: LossMode) {
  const asked = `${params.buckets ?? ''}|${params.osds ?? ''}|${params.shelves ?? ''}|${params.behind ?? ''}`;
  const [held, setHeld] = useState<{ readonly seen: string; readonly wrote: string | undefined; readonly chosen: Chosen }>(() => ({ seen: asked, wrote: undefined, chosen: chosenOf(params) }));
  let { chosen } = held;
  if (held.seen !== asked) {
    if (held.wrote !== asked) chosen = chosenOf(params);
    setHeld({ seen: asked, wrote: undefined, chosen });
  }
  const write = (next: Chosen, nextMode: LossMode = mode) => {
    const lists = { buckets: [...next.buckets].join(','), osds: [...next.osds].join(','), shelves: [...next.shelves].join(','), behind: [...next.behind].join(',') };
    const fits = Object.values(lists).every((text) => text.length <= MAX_PARAM);
    setHeld({ seen: asked, wrote: fits ? `${lists.buckets}|${lists.osds}|${lists.shelves}|${lists.behind}` : '|||', chosen: next });
    // Said of the disks that are still chosen.
    const partial = partialOf(params).filter((id) => next.osds.has(id)).slice(0, 100).join(',');
    setParams({ mode: nextMode, ...(partial === '' ? {} : { partial }), ...(fits ? Object.fromEntries(Object.entries(lists).filter(([, text]) => text !== '')) : {}) });
  };
  return [chosen, write] as const;
}

function Simulate({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, setParams } = context;
  const { params } = route;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const crush = useCrush(connection);
  const { model } = crush;
  const mode: LossMode = isLossMode(params.mode) ? params.mode : 'outage';
  const [chosen, write] = useChosen(params, setParams, mode);
  const [level, setLevel] = useState<string | undefined>(undefined);
  const [query, setQuery] = useState('');
  const levels = useMemo(() => (model === undefined ? [] : levelsOf(model)), [model]);
  const crushless = chosen.buckets.size === 0 && chosen.osds.size === 0;
  const at =
    level !== undefined && levels.includes(level) ? level : crushless && chosen.shelves.size > 0 ? SHELF_LEVEL : crushless && chosen.behind.size > 0 ? BEHIND_LEVEL : chosen.buckets.size === 0 && chosen.osds.size > 0 ? 'osd' : (levels[0] ?? 'osd');
  const physicalAt = at === SHELF_LEVEL || at === BEHIND_LEVEL;
  const physicalChosen = chosen.shelves.size > 0 || chosen.behind.size > 0;
  const shelves = useShelves(connection, physicalAt || physicalChosen ? NO_PARAMS : undefined);
  const physical = useMemo(() => (shelves.data === undefined ? undefined : physicalGroups(shelves.data, chosen)), [shelves.data, chosen]);

  const targets = useMemo<readonly Target[]>(() => {
    if (model === undefined) return [];
    if (at === SHELF_LEVEL || at === BEHIND_LEVEL) return [];
    const nodes = at === 'osd' ? [...model.osdById.values()] : [...model.byKey.values()].filter((node) => node.bucket !== undefined && node.type === at);
    return nodes.map((node) => ({ key: node.key, node })).sort((a, b) => a.node.name.localeCompare(b.node.name, 'en', { numeric: true }));
  }, [model, at]);
  const words = query.trim().toLowerCase();
  const rows = useMemo(() => (words === '' ? targets : targets.filter(({ node }) => node.name.toLowerCase().includes(words) || node.osd?.class === words || node.path.some((name) => name.toLowerCase() === words))), [targets, words]);

  const partial = partialOf(params).filter((id) => chosen.osds.has(id));

  // A name in the address that the cluster does not have is told and left out of the question.
  const known = useMemo(() => {
    if (model === undefined) return undefined;
    const buckets = [...chosen.buckets].filter((name) => model.bucketByName.has(name)).sort();
    const osds = [...chosen.osds].filter((id) => model.osdById.has(id)).sort((a, b) => a - b);
    const groups = (physical?.groups ?? []).filter((group) => group.osds.length > 0);
    const empty = (physical?.groups ?? []).filter((group) => group.osds.length === 0).map((group) => group.name);
    const unknown = [...[...chosen.buckets].filter((name) => !model.bucketByName.has(name)), ...[...chosen.osds].filter((id) => !model.osdById.has(id)).map((id) => `osd.${id}`), ...(physical?.unknown ?? [])];
    return { buckets, osds, groups, empty, unknown };
  }, [model, chosen, physical]);
  // Shelves that are chosen wait for the shelves to be read: a question without them would be another question.
  const waiting = physicalChosen && physical === undefined;
  const none = known === undefined || (known.buckets.length === 0 && known.osds.length === 0 && known.groups.length === 0);
  // The backend must know it too: a placement group that does not work may need an OSD that nobody can name.
  const others = partial.length > 0 || (physical !== undefined && physical.maybe.length > 0);
  const many = known !== undefined && known.osds.length > MAX_OSDS;
  const answer = useAnswer<LossReport>(
    connection,
    ACTIONS.simulateLoss,
    none || many || waiting || known === undefined ? undefined : { mode, buckets: known.buckets, osds: known.osds, ...(known.groups.length === 0 ? {} : { groups: known.groups }), ...(others ? { other_osds_may_be_on_the_disks: true } : {}) },
  );

  const paused = stoppedOf(cluster?.flags, answer.data?.io_stopped) !== undefined;

  const toggle = ({ node }: Target) => {
    const buckets = new Set(chosen.buckets);
    const osds = new Set(chosen.osds);
    if (node.osd !== undefined) {
      if (!osds.delete(node.osd.id)) osds.add(node.osd.id);
    } else if (!buckets.delete(node.name)) buckets.add(node.name);
    write({ ...chosen, buckets, osds });
  };
  const without = <K extends keyof Chosen>(key: K, value: Chosen[K] extends ReadonlySet<infer V> ? V : never) => write({ ...chosen, [key]: new Set([...(chosen[key] as ReadonlySet<unknown>)].filter((other) => other !== value)) });
  const selected = useMemo(() => new Set(targets.filter(({ node }) => (node.osd === undefined ? chosen.buckets.has(node.name) : chosen.osds.has(node.osd.id))).map((target) => target.key)), [targets, chosen]);

  let body;
  if (connection.status === 'failed' && model === undefined) {
    body = <NotOpen connection={connection} openPage={context.openPage} />;
  } else if (crush.failure !== undefined && model === undefined) {
    body = <EmptyState icon="octagon-x" title={trouble?.kind === 'mismatch' ? 'Nothing is shown' : 'The CRUSH map could not be read'} hint={trouble?.kind === 'mismatch' ? undefined : crush.failure} action={{ label: 'Retry', onSelect: crush.retry }} />;
  } else if (model === undefined) {
    body = <EmptyState icon="loader" title="Reading the CRUSH map" />;
  } else {
    body = (
      <div className={styles.levels}>
        <div>
          <SegmentedControl label="What fails" value={at} onValueChange={setLevel} options={levels.map((type) => ({ value: type, label: LEVEL_LABELS[type] ?? pluralOf(levelName(type)).replace(/^./, (first) => first.toUpperCase()) }))} />
        </div>
        <div className={styles.splitWide}>
          <div className={styles.pane}>
            {physicalAt ? null : (
              <div className={styles.field}>
                <SearchField label="Filter by name, place or class" placeholder="Filter by name, place or class" value={query} onValueChange={setQuery} />
              </div>
            )}
            <div className={styles.grow}>
              {physicalAt ? (
                <PhysicalTable at={at} answer={shelves} chosen={chosen} write={write} />
              ) : (
                <DataTable
                  label="What can fail"
                  rows={rows}
                  getRowKey={(target) => target.key}
                  columns={at === 'osd' ? OSD_COLUMNS : BUCKET_COLUMNS}
                  selection={{ selected, onToggle: toggle, label: ({ node }) => `Simulate the failure of ${node.name}` }}
                  onRowActivate={toggle}
                />
              )}
            </div>
            {physicalAt ? (
              <p className={`${styles.prose} ${styles.muted}`}>
                {at === BEHIND_LEVEL
                  ? 'The disks behind a host are every drive it reaches, in its own bays and in shelves it shares: the OSDs of every host that use them are lost. A server that fails without its disks is the host in CRUSH.'
                  : 'Shelves come from the drives each host reports. A shelf that two hosts share is one shelf: its loss takes the OSDs of both.'}
              </p>
            ) : null}
          </div>
          <div className={styles.scroll}>
            <SectionCard title="What happens to them" pad>
              <div className={styles.pane}>
                <div>
                  <SegmentedControl label="What happens to them" value={mode} onValueChange={(next) => write(chosen, next)} options={[{ value: 'outage', label: 'Short outage' }, { value: 'permanent', label: 'Lost for good' }]} />
                </div>
                <p className={styles.prose}>{MODES[mode]}</p>
                {none && !physicalChosen ? null : (
                  <div className={styles.chips}>
                    {[...chosen.buckets].map((name) => (
                      <Chip key={name} onRemove={() => without('buckets', name)}>{name}</Chip>
                    ))}
                    {[...chosen.shelves].map((id) => (
                      <Chip key={`shelf ${id}`} onRemove={() => without('shelves', id)}>{`shelf ${shelves.data?.shelves.find((shelf) => shelf.id === id)?.name ?? (shelves.data === undefined ? 'that is being read' : id)}`}</Chip>
                    ))}
                    {[...chosen.behind].map((name) => (
                      <Chip key={`behind ${name}`} onRemove={() => without('behind', name)}>{`disks behind ${name}`}</Chip>
                    ))}
                    {[...chosen.osds].sort((a, b) => a - b).map((id) => (
                      <Chip key={id} onRemove={() => without('osds', id)}>{`osd.${id}`}</Chip>
                    ))}
                    <Button size="row" variant="ghost" onClick={() => write({ buckets: new Set(), osds: new Set(), shelves: new Set(), behind: new Set() })}>Clear</Button>
                  </div>
                )}
              </div>
            </SectionCard>
            {known === undefined || known.unknown.length === 0 ? null : <Notice tone="warning">{`This cluster has no ${known.unknown.join(', ')}.`}</Notice>}
            {physical === undefined ? null : physical.unread.map((host) => (
              <Notice key={host.name} tone={host.state === 'reading' ? 'info' : 'warning'}>{`The disks of ${host.name} are not in the result: the host is ${host.state === 'reading' ? `still being read${host.upload === undefined || host.reason === undefined ? '' : ` (${host.reason.replace(/\.$/, '')})`}. The result updates by itself.` : `not read. ${host.reason ?? ''}`}`.trim()}</Notice>
            ))}
            {physical === undefined ? null : physical.concluded.map((words) => (
              <Notice key={words} tone="info">{words}</Notice>
            ))}
            {known === undefined || known.empty.length === 0 ? null : <Notice tone="info">{`No known OSD has a device on ${known.empty.join(', ')}.`}</Notice>}
            {physical === undefined || physical.maybe.length === 0 ? null : (
              <Notice tone="warning">{`Not every device of ${namesOf(physical.maybe)} has a known slot: these OSDs may also be lost, and the result leaves them out.`}</Notice>
            )}
            {partial.length === 0 ? null : <Notice tone="warning">{`Other OSDs may be on these disks (${namesOf(partial)}); this result leaves them out.`}</Notice>}
            {many ? <Notice tone="warning">{`At most ${formatCount(MAX_OSDS)} OSDs can be chosen one by one. Choose their hosts or racks.`}</Notice> : null}
            {waiting ? (
              <EmptyState compact icon="loader" title="Reading the shelves" />
            ) : none && (physical?.unread.length ?? 0) > 0 ? (
              <EmptyState compact icon="server" title="Nothing can be computed" hint="Of what is chosen, no OSD is known. Choose something else, or read the drives of the host first." />
            ) : none ? (
              <EmptyState compact icon="mouse-pointer-click" title="Choose what fails" hint="Select one or more hosts, shelves, other buckets or OSDs. They all fail at the same time. Nothing is changed in the cluster." />
            ) : (
              <Answered answer={answer} cluster={cluster} aged={false} what="The result" notFound="What is chosen does not exist any more.">
                {(report) => <Result report={report} cluster={cluster} others={others || report.other_osds_may_be_on_the_disks === true} />}
              </Answered>
            )}
          </div>
        </div>
      </div>
    );
  }

  return (
    <ViewFrame label="Failure simulator content" fill header={<PageHeader title={TITLE} subtitle={connection.name ?? PLUGIN_NAME} tile={{ icon: 'flask-conical', tone: TILE.tone }} facts={[{ text: 'A calculation: nothing is changed' }]} />}>
      <div className={trouble === undefined && !paused ? styles.container : `${styles.container} ${styles.bannered}`}>{trouble === undefined && !paused ? null : <Stack gap={8}><Paused cluster={cluster} said={answer.data?.io_stopped} /><Banner trouble={trouble} /></Stack>}{body}</div>
    </ViewFrame>
  );
}

/** What happens to each pool when a set of OSDs, hosts or other buckets is away, for a while or for good. */
export const simulatePage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'flask-conical', layout: 'frame', Body: Simulate } satisfies CustomPageV1;

export { SIMULATE_PAGE };
