import { CellView, CodeEditor, type Cell, type DataTableColumn, type StatItem } from '@omniviewdev/kit';
import type { ContextV1, DetailPageV1, DetailPageViewV1, DetailSection, DetailState, DetailTabContent, DetailView, FrameV1, ListPageV1, ListPageViewV1, ListSource, ListSummaryV1, ShellScopeFace } from '@omniviewdev/runtime/ui/pages/v1';
import { resourceVisualKey, typeVisualKey, type HostRecord } from '@omniviewdev/runtime/ui/v2';
import { useMemo } from 'react';

import { agedState, formatCount, freshnessCue, isUpdating, partName, partWords, timeWords, type ClusterBody, type Unread } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useCluster } from '../data/useCluster';
import { useRecords } from '../data/useRecords';
import { PART_OF_TYPE, PG_TYPE, POOL_TYPE, PROVIDER } from '../ids';
import { oldestOf, partOf, type Trouble } from '../model/freshness';
import { Banner } from '../parts/Banner';
import styles from '../parts/parts.module.css';
import { PLUGIN_NAME, TILE } from '../plugin';
import { freshnessSection, pairs, status, text } from './cells';
import type { KindColumn, KindDefinition, Row } from './definition';

// The one list page and the one detail page of the plugin. The host draws them from the definition of a type; nothing here knows which type it is given.

type Observed = { readonly unread?: readonly Unread[] };

/** The most characters a scope face's text may have (`ShellScopeFace.text`). */
const FACE_LIMIT = 24;

/** The scope lane's Connection face, with one line on what the records are not fresh about. */
export function connectionFace(connection: Pick<CephConnection, 'name' | 'status'>, cue?: string): ShellScopeFace {
  const name = connection.name ?? (connection.status === 'loading' ? 'Loading…' : 'None');
  return { label: 'Connection', icon: 'server', text: name.length > FACE_LIMIT ? `${name.slice(0, FACE_LIMIT - 1)}…` : name, role: 'connection', ...(cue === undefined ? {} : { cue }) };
}

const cellText = (cell: Cell): string => {
  switch (cell.kind) {
    case 'text':
    case 'ref':
      return cell.text;
    case 'status':
      return cell.label;
    case 'tags':
      return cell.items.map((item) => item.text).join(' ');
    default:
      return '';
  }
};

function tableColumn<TRow>(spec: KindColumn<TRow>): DataTableColumn<TRow> {
  const { sort } = spec;
  return {
    id: spec.id, header: spec.header, fit: spec.fit, cell: (row) => <CellView cell={spec.cell(row)} />, text: (row) => cellText(spec.cell(row)),
    ...(spec.width === undefined ? {} : { width: spec.width }),
    ...(spec.align === undefined ? {} : { align: spec.align }),
    ...(spec.fit === 'id' ? { required: true } : {}),
    ...(spec.hidden === undefined ? {} : { defaultHidden: spec.hidden }),
    ...(sort === undefined ? {} : { sortKey: sort, sortKind: spec.numeric === true ? ('number' as const) : ('text' as const) }),
  };
}

/** Why the cluster gives no list of a type, from the state of the part that holds it, or undefined when the part was read. */
export function missingPart(cluster: ClusterBody | undefined, part: string): string | undefined {
  const state = cluster?.parts.find((candidate) => candidate.part === part);
  return state === undefined || state.state === 'ok' || state.data_at !== undefined ? undefined : partWords(state);
}

/** The quiet word while the part behind a type is being renewed. It is told from the cluster, whose marks do not flicker. */
const renewCue = (cluster: ClusterBody | undefined, type: string): string | undefined => (cluster?.parts.some((part) => part.part === PART_OF_TYPE[type] && isUpdating(part)) !== true ? undefined : cluster.restless !== true ? 'Updating' : `Updating, data from ${new Date(partOf(cluster, PART_OF_TYPE[type]!)?.data_at ?? cluster.data_as_of ?? Date.now()).toLocaleTimeString()}`);

/**
 * What stands over the rows of a list: that the data is old, since when and why, and that the list is cut. The host draws a list and has no other place for it than the figures under the header, so it is said as figures.
 */
export function listSummary(trouble: Trouble | undefined, body: Observed | undefined, cut: { readonly total: number; readonly listed: number } | undefined): ListSummaryV1 | undefined {
  const stats: StatItem[] = [];
  if (trouble !== undefined) {
    const oldest = oldestOf(body?.unread ?? []);
    const since = timeWords(trouble.since);
    stats.push({ label: 'This cluster', value: trouble.short, tone: trouble.tone, note: since === undefined ? trouble.title : `Since ${since}` });
    if (oldest !== undefined) stats.push({ label: 'This list is old, from', value: timeWords(oldest), note: 'or later' });
    else if (trouble.partly) stats.push({ label: 'This list', value: 'Is current', note: trouble.kind === 'no_manager' ? 'The monitors report it' : 'Other data is old' });
  }
  const first = body?.unread?.find((note) => note.state === 'stale' && !isUpdating(note));
  if (trouble === undefined && first !== undefined) stats.push({ label: 'Old data in this list', value: partName(first.part), tone: 'warning', note: `From ${timeWords(oldestOf(body?.unread ?? [])) ?? 'an unknown time'} or later` });
  if (cut !== undefined) stats.push({ label: 'Listed', value: `${formatCount(cut.listed)} of ${formatCount(cut.total)}`, tone: 'warning', note: 'Filters and counts cover only what is listed' });
  return stats.length === 0 ? undefined : { stats, columns: stats.length > 2 ? 3 : 2 };
}

/** The banner as a section, for the tabs that the host draws. Its text is a value, because the host cuts the text of a list to one line. */
const troubleSection = (trouble: Trouble): DetailSection => ({
  ...pairs('trouble', trouble.title, [
    ['State', status(trouble.short, trouble.tone === 'error' ? 'error' : 'attention')],
    ['Since', trouble.since === undefined ? undefined : text(timeWords(trouble.since))],
    ['What it means', text(trouble.text)],
  ], { placement: 'main', labelWidth: 96 }),
  priority: 0,
});

/** A tab under the banner. */
function underBanner(content: DetailTabContent, trouble: Trouble): DetailTabContent {
  if (content.kind === 'overview') return { ...content, sections: [troubleSection(trouble), ...content.sections] };
  if (content.kind !== 'custom') return content;
  return { ...content, content: <div className={content.fill === true ? styles.filled : styles.pane}><Banner trouble={trouble} />{content.content}</div> };
}

const paramsOf = <TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>, row: Row<TBody, TMore>): Readonly<Record<string, string>> => (kind.identity === 'name' ? { name: kind.name(row.body) } : { id: row.id });

const rowOf = <TBody, TMore>(record: HostRecord, body: TBody, more: (body: TBody) => TMore): Row<TBody, TMore> => ({ key: record.key, id: record.record.reference.address.id, body, record, more: more(body) });

function useKindList<TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>, context: ContextV1): ListPageViewV1<Row<TBody, TMore>> {
  const { cluster, connection, trouble } = useCluster(context.plugin, context.route.connection);
  const read = useRecords<TBody>(connection, kind.type);
  const more = kind.useMore(connection);
  const { records, bodies } = read;
  const rows = useMemo(() => records.map((record, i) => rowOf(record, bodies[i]!, more)), [records, bodies, more]);
  const missing = rows.length === 0 ? missingPart(cluster, PART_OF_TYPE[kind.type] ?? '') : undefined;
  const problems = kind.type === PG_TYPE ? cluster?.counts.problem_pgs : undefined;
  const cue = problems?.truncated === true ? `First ${rows.length} of ${problems.total}` : (freshnessCue(rows[0]?.body) ?? renewCue(cluster, kind.type));
  let state: ListSource<never>['state'] = read.state;
  if (read.state.kind === 'loading' || read.conflict === true) {
    // It is on its way, or it is another cluster's: what is missing of the old one says nothing.
  } else if (missing !== undefined) state = { kind: 'failed', message: trouble === undefined ? missing : `${trouble.title}. ${missing}`, ...(read.state.kind === 'failed' && read.state.retry !== undefined ? { retry: read.state.retry } : {}) };
  else if (connection.status === 'ready' && !read.served) state = { kind: 'failed', message: `This connection does not serve ${kind.nouns.other}.` };
  const frame: FrameV1 = { tab: { title: kind.nouns.other, icon: kind.icon }, path: [PLUGIN_NAME, kind.nouns.other], scope: [connectionFace(connection, cue)] };
  const summary = listSummary(trouble, rows[0]?.body, problems?.truncated === true ? { total: problems.total, listed: rows.length } : undefined);
  return { frame, ...(summary === undefined ? {} : { summary }), source: { state, rows, complete: read.complete && problems?.truncated !== true, refreshing: read.refreshing, refresh: read.refresh }, record: (row) => row.record };
}

export function listPage<TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>): ListPageV1<Row<TBody, TMore>> {
  const columns = kind.columns.map((spec) => tableColumn(spec));
  return {
    kind: 'list',
    resourceType: typeVisualKey(PROVIDER, kind.type),
    definition: {
      title: kind.nouns.other,
      nouns: kind.nouns,
      tile: { icon: kind.icon, tone: TILE.tone, type: typeVisualKey(PROVIDER, kind.type) },
      columns,
      defaultSort: kind.defaultSort,
      ...(kind.quickFilters === undefined ? {} : { quickFilters: kind.quickFilters }),
      lines: 1,
      getRowKey: (row) => row.key,
      searchText: (row) => kind.columns.map((column) => cellText(column.cell(row))).join(' ').toLowerCase(),
      rowDetail: (row) => ({ page: kind.detailPage, params: paramsOf(kind, row) }),
      rowLabel: (row) => kind.name(row.body),
    },
    usePage: (context) => useKindList(kind, context),
  };
}

function useKindDetail<TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>, context: ContextV1): DetailPageViewV1 {
  const { params } = context.route;
  const { cluster, connection, trouble } = useCluster(context.plugin, context.route.connection);
  const read = useRecords<TBody>(connection, kind.type);
  const more = kind.useMore(connection);
  const { records, bodies } = read;
  // The palette knows only the id of an object; a page of the plugin knows its name.
  const wanted = params.id ?? params.name ?? '';
  const byId = params.id !== undefined || kind.identity === 'id';
  const row = useMemo(() => {
    const i = records.findIndex((candidate, at) => (byId ? candidate.record.reference.address.id === wanted : kind.name(bodies[at]!) === wanted));
    return i < 0 ? undefined : rowOf(records[i]!, bodies[i]!, more);
  }, [records, bodies, byId, wanted, kind, more]);
  const detail = kind.useDetail(connection, row?.body, row?.more);

  const view = useMemo<DetailView | undefined>(() => {
    if (row === undefined || detail === undefined) return undefined;
    // A manager that is away makes only some records old, and each says it of itself.
    // The states of the other types come from their own record, which says itself that it is old.
    const old = trouble !== undefined && (!trouble.partly || (kind.type === POOL_TYPE && (row.body.unread ?? []).some((note) => note.state === 'stale' && !isUpdating(note))));
    const tabs: Record<string, DetailTabContent> = {
      overview: { kind: 'overview', sections: [...freshnessSection(row.body), ...detail.sections] },
      ...detail.tabs,
      json: { kind: 'custom', fill: true, content: <CodeEditor uri={`ceph://${kind.detailPage}/${encodeURIComponent(row.id)}.json`} language="json" value={JSON.stringify(row.record.record.body, null, 2)} readOnly accessibleLabel={`${kind.nouns.one} ${kind.name(row.body)} as JSON`} /> },
    };
    return {
      visual: resourceVisualKey(row.record.addressKey),
      extensionScopeKey: row.key,
      ...(detail.state === undefined ? {} : { state: agedState(detail.state, old) }),
      facts: [...(trouble === undefined ? [] : [trouble.short]), ...(detail.facts ?? [])].slice(0, 4).map((fact) => ({ text: fact })),
      ...(detail.counts === undefined ? {} : { counts: detail.counts }),
      tabs: trouble === undefined ? tabs : Object.fromEntries(Object.entries(tabs).map(([id, content]) => [id, underBanner(content, trouble)])),
    };
  }, [row, detail, kind, trouble]);

  let state: DetailState;
  if (wanted === '') state = { kind: 'not-found' };
  else if (view !== undefined) state = read.state.kind === 'failed' ? { kind: 'failed', message: read.state.message, retry: read.state.retry } : { kind: 'ready' };
  else if (read.state.kind === 'failed') state = { kind: 'failed', message: read.state.message, retry: read.state.retry };
  else if (read.state.kind === 'loading' || !read.complete) state = { kind: 'loading' };
  else if (!read.served) state = { kind: 'failed', message: `This connection does not serve ${kind.nouns.other}.` };
  else state = { kind: 'not-found', message: kind.type === PG_TYPE ? `${wanted} is not among the placement groups with problems: it is active+clean, or it does not exist${cluster?.counts.problem_pgs?.truncated === true ? ', or it is one of those that the list has no room for' : ''}.` : `This cluster has no ${kind.nouns.one} ${wanted}. It may have been removed.` };
  if (state.kind === 'not-found' && trouble !== undefined && wanted !== '') state = { ...state, message: `${trouble.title}. In the old data: ${state.message}` };

  return {
    scope: [connectionFace(connection, freshnessCue(row?.body) ?? renewCue(cluster, kind.type))],
    source: { state, view, refreshing: read.refreshing, refresh: read.refresh },
    resourceReference: row?.record.record.reference,
    record: state.kind === 'ready' && row !== undefined ? () => row.record : undefined,
  };
}

export function detailPage<TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>): DetailPageV1 {
  return {
    kind: 'detail',
    resourceType: typeVisualKey(PROVIDER, kind.type),
    definition: {
      kind: kind.nouns.one,
      tile: { icon: kind.icon, tone: TILE.tone, type: typeVisualKey(PROVIDER, kind.type) },
      identity: { name: kind.identity },
      list: { page: kind.listPage, label: kind.nouns.other },
      tabs: [...(kind.firstTab === undefined ? [] : [kind.firstTab]), { id: 'overview', label: kind.firstTab === undefined ? 'Overview' : 'Details', icon: 'layout-dashboard' }, ...(kind.extraTabs ?? []), { id: 'json', label: 'JSON', icon: 'braces' }],
    },
    usePage: (context) => useKindDetail(kind, context),
  };
}
