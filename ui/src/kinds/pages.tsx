import { CellView, CodeEditor, type Cell, type DataTableColumn } from '@omniviewdev/kit';
import type { ContextV1, DetailPageV1, DetailPageViewV1, DetailState, DetailView, FrameV1, ListPageV1, ListPageViewV1, ListSource, ShellScopeFace } from '@omniviewdev/runtime/ui/pages/v1';
import { resourceVisualKey, typeVisualKey, type HostRecord } from '@omniviewdev/runtime/ui/v2';
import { useMemo } from 'react';

import { freshnessCue, partWords, type ClusterBody, type Unread } from '../ceph';
import { useCephConnection, type CephConnection } from '../data/connection';
import { useCluster } from '../data/useCluster';
import { useRecords } from '../data/useRecords';
import { PROVIDER } from '../ids';
import { PLUGIN_NAME, TILE } from '../plugin';
import { freshnessSection } from './cells';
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

const paramsOf = <TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>, row: Row<TBody, TMore>): Readonly<Record<string, string>> => (kind.identity === 'name' ? { name: kind.name(row.body) } : { id: row.id });

const rowOf = <TBody, TMore>(record: HostRecord, more: (body: TBody) => TMore): Row<TBody, TMore> => {
  const body = record.record.body as unknown as TBody;
  return { key: record.key, id: record.record.reference.address.id, body, record, more: more(body) };
};

function useKindList<TBody extends Observed, TMore>(kind: KindDefinition<TBody, TMore>, context: ContextV1): ListPageViewV1<Row<TBody, TMore>> {
  const { cluster, connection } = useCluster(context.plugin, context.route.connection);
  const read = useRecords(connection, kind.type);
  const more = kind.useMore(connection);
  const { records } = read;
  const rows = useMemo(() => records.map((record) => rowOf(record, more)), [records, more]);
  const missing = rows.length === 0 ? missingPart(cluster, kind.part) : undefined;
  const problems = kind.part === 'pgs' ? cluster?.counts.problem_pgs : undefined;
  const cue = problems?.truncated === true ? `First ${rows.length} of ${problems.total}` : freshnessCue(rows[0]?.body);
  let state: ListSource<never>['state'] = read.state;
  if (missing !== undefined) state = { kind: 'failed', message: missing, ...(read.state.kind === 'failed' && read.state.retry !== undefined ? { retry: read.state.retry } : {}) };
  else if (connection.status === 'ready' && !read.served) state = { kind: 'failed', message: `This connection does not serve ${kind.nouns.other}.` };
  const frame: FrameV1 = { tab: { title: kind.nouns.other, icon: kind.icon }, path: [PLUGIN_NAME, kind.nouns.other], scope: [connectionFace(connection, cue)] };
  return { frame, source: { state, rows, complete: read.complete && problems?.truncated !== true, refreshing: read.refreshing, refresh: read.refresh }, record: (row) => row.record };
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
  const connection = useCephConnection(context.plugin, context.route.connection);
  const read = useRecords(connection, kind.type);
  const more = kind.useMore(connection);
  const { records } = read;
  // The palette knows only the id of an object; a page of the plugin knows its name.
  const wanted = params.id ?? params.name ?? '';
  const byId = params.id !== undefined || kind.identity === 'id';
  const row = useMemo(() => {
    const record = records.find((candidate) => (byId ? candidate.record.reference.address.id === wanted : kind.name(candidate.record.body as unknown as TBody) === wanted));
    return record === undefined ? undefined : rowOf(record, more);
  }, [records, byId, wanted, kind, more]);
  const detail = kind.useDetail(connection, row?.body, row?.more);

  const view = useMemo<DetailView | undefined>(() => {
    if (row === undefined || detail === undefined) return undefined;
    return {
      visual: resourceVisualKey(row.record.addressKey),
      extensionScopeKey: row.key,
      ...(detail.state === undefined ? {} : { state: detail.state }),
      facts: (detail.facts ?? []).map((fact) => ({ text: fact })),
      ...(detail.counts === undefined ? {} : { counts: detail.counts }),
      tabs: {
        overview: { kind: 'overview', sections: [...freshnessSection(row.body), ...detail.sections] },
        ...detail.tabs,
        json: { kind: 'custom', fill: true, content: <CodeEditor uri={`ceph://${kind.detailPage}/${encodeURIComponent(row.id)}.json`} language="json" value={JSON.stringify(row.body, null, 2)} readOnly accessibleLabel={`${kind.nouns.one} ${kind.name(row.body)} as JSON`} /> },
      },
    };
  }, [row, detail, kind]);

  let state: DetailState;
  if (wanted === '') state = { kind: 'not-found' };
  else if (view !== undefined) state = read.state.kind === 'failed' ? { kind: 'failed', message: read.state.message, retry: read.state.retry } : { kind: 'ready' };
  else if (read.state.kind === 'failed') state = { kind: 'failed', message: read.state.message, retry: read.state.retry };
  else if (read.state.kind === 'loading' || !read.complete) state = { kind: 'loading' };
  else if (!read.served) state = { kind: 'failed', message: `This connection does not serve ${kind.nouns.other}.` };
  else state = { kind: 'not-found', message: kind.part === 'pgs' ? `${wanted} is not among the placement groups with problems: it is active+clean, or it does not exist.` : `This cluster has no ${kind.nouns.one} ${wanted}. It may have been removed.` };

  return {
    scope: [connectionFace(connection, freshnessCue(row?.body))],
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
