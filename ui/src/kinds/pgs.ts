import type { Cell } from '@omniviewdev/kit';
import type { DetailListRow } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo } from 'react';

import { agedState, isStale, NO_OSD, type OSDBody, type PGBody, type PoolBody } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useRecords } from '../data/useRecords';
import { OSD_TYPE, PG_PAGE, PG_TYPE, POOL_TYPE } from '../ids';
import { crushLink, osdLink, poolLink } from '../links';
import { osdState } from '../model/crush';
import { redundancyWords } from '../model/protection';
import { pairs, status, text } from './cells';
import type { KindColumn, KindDefinition, KindDetail, Row } from './definition';

export type PGMore = { readonly pool: PoolBody | undefined };
type PGRow = Row<PGBody, PGMore>;

const STATE_WORDS: Readonly<Record<string, string>> = {
  active: 'serves I/O',
  clean: 'every copy is in its place',
  degraded: 'some objects have fewer copies than they should',
  undersized: 'it is on fewer OSDs than the pool asks for',
  peered: 'its OSDs agree, but there are too few of them for I/O',
  peering: 'its OSDs are agreeing on what they hold',
  remapped: 'it is served from other OSDs than CRUSH chooses',
  backfilling: 'whole copies are being written to an OSD',
  backfill_wait: 'it waits for its turn to be written to an OSD',
  backfill_toofull: 'the OSD that should receive it is too full',
  recovering: 'missing objects are being copied',
  recovery_wait: 'it waits for its turn to recover',
  recovery_toofull: 'recovery stopped because an OSD is too full',
  recovery_unfound: 'recovery stopped because objects have no known copy',
  backfill_unfound: 'backfill stopped because objects have no known copy',
  inconsistent: 'a scrub found copies that differ',
  repair: 'Ceph is repairing copies that differ',
  failed_repair: 'a repair did not succeed',
  incomplete: 'no OSD that is up holds a full history of it',
  down: 'an OSD that is needed to read it is down',
  stale: 'its primary OSD has stopped reporting',
  unknown: 'the manager has no report of it',
  scrubbing: 'its copies are being compared',
  deep: 'the scrub reads the data, not only the metadata',
  snaptrim: 'deleted snapshots are being removed',
  snaptrim_wait: 'it waits to remove deleted snapshots',
  laggy: 'a copy answers late',
  wait: 'it waits until an old lease has ended',
};

/** What a state asks of a person: an error when I/O stops or data is damaged, attention while copies are missing or move, nothing for routine work. */
export function pgRole(state: string): 'error' | 'attention' | 'healthy' {
  const words = new Set(state.split('+'));
  const has = (...names: readonly string[]) => names.some((name) => words.has(name));
  if (!words.has('active') || has('down', 'incomplete', 'stale', 'unknown', 'inconsistent', 'failed_repair', 'recovery_unfound', 'backfill_unfound')) return 'error';
  return has('degraded', 'undersized', 'remapped', 'backfilling', 'backfill_wait', 'backfill_toofull', 'recovering', 'recovery_wait', 'recovery_toofull', 'laggy', 'wait') || !words.has('clean') ? 'attention' : 'healthy';
}

const pgState = (pg: PGBody) => agedState({ label: pg.state.replaceAll('+', ' + '), role: pgRole(pg.state) }, isStale(pg, 'pgs'));

const ROLE_ORDER = { error: 0, attention: 1, healthy: 2 } as const;
const setCell = (osds: readonly number[]): Cell => (osds.length === 0 ? { kind: 'none', reason: 'No OSD' } : { kind: 'tags', items: osds.map((osd) => (osd === NO_OSD ? { text: 'none', tone: 'error' as const } : { text: String(osd), to: osdLink(osd) })) });
const missing = (row: PGRow): number | undefined => (row.more.pool === undefined ? undefined : row.more.pool.size - row.body.acting.filter((osd) => osd !== NO_OSD).length);

const columns: ReadonlyArray<KindColumn<PGRow>> = [
  { id: 'id', header: 'ID', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.id, to: { page: PG_PAGE, params: { id: row.id } } }), sort: (row) => row.id },
  { id: 'state', header: 'State', fit: 'flex', cell: (row) => status(pgState(row.body).label, pgState(row.body).role), sort: (row) => ROLE_ORDER[pgRole(row.body.state)], numeric: true },
  { id: 'pool', header: 'Pool', fit: 'flex', cell: (row) => (row.more.pool === undefined ? text(row.body.pool) : { kind: 'ref', text: row.more.pool.name, to: poolLink(row.more.pool.name) }), sort: (row) => row.more.pool?.name },
  { id: 'missing', header: 'Copies missing', fit: 'fixed', width: 116, align: 'end', cell: (row) => text(missing(row), 'The pool was not read'), sort: missing, numeric: true },
  { id: 'acting', header: 'Served by', fit: 'fixed', width: 200, cell: (row) => setCell(row.body.acting) },
  { id: 'up', header: 'Should be on', fit: 'fixed', width: 200, cell: (row) => setCell(row.body.up), hidden: true },
];

function usePGMore(connection: CephConnection): (body: PGBody) => PGMore {
  const pools = useRecords<PoolBody>(connection, POOL_TYPE).bodies;
  return useMemo(() => {
    const byId = new Map(pools.map((pool) => [pool.id, pool]));
    return (body) => ({ pool: byId.get(body.pool) });
  }, [pools]);
}

const setRows = (set: readonly number[], primary: number, osds: ReadonlyMap<number, OSDBody>): readonly DetailListRow[] =>
  set.map((id, i): DetailListRow => {
    if (id === NO_OSD) return { id: `${i}`, lead: { kind: 'status', label: 'Missing', role: 'error' }, title: { kind: 'text', text: `Position ${i}` } };
    const osd = osds.get(id);
    const state = osd === undefined ? undefined : osdState(osd);
    return {
      id: `${i}`, ...(state === undefined ? {} : { lead: { kind: 'status', label: state.label, role: state.role } as const }),
      title: { kind: 'ref', text: `osd.${id}`, to: osdLink(id) }, detail: [osd?.host === undefined ? undefined : `host ${osd.host}`, id === primary ? 'primary, serves the clients' : undefined].filter((part) => part !== undefined).join(', '),
    };
  });

export function pgDetail(pg: PGBody, more: PGMore, osds: ReadonlyMap<number, OSDBody>): KindDetail {
  const { pool } = more;
  const moved = pg.up.length !== pg.acting.length || pg.up.some((osd, i) => osd !== pg.acting[i]);
  return {
    state: pgState(pg),
    ...(pool === undefined ? {} : { facts: [`pool ${pool.name}`] }),
    sections: [
      { kind: 'list', id: 'state', title: 'What the state says', placement: 'main', rows: pg.state.split('+').map((word) => ({ id: word, title: { kind: 'text', text: word }, detail: STATE_WORDS[word] ?? 'A state this plugin does not know.' })) },
      { kind: 'list', id: 'acting', title: 'Served by', placement: 'main', count: pg.acting.length, rows: pg.acting.length === 0 ? [{ id: 'none', lead: { kind: 'status', label: 'None', role: 'error' }, title: { kind: 'text', text: 'No OSD serves it' } }] : setRows(pg.acting, pg.acting_primary, osds) },
      ...(moved ? [{ kind: 'list' as const, id: 'up', title: 'Should be on', placement: 'main' as const, count: pg.up.length, rows: setRows(pg.up, pg.up_primary, osds) }] : []),
      pairs('pool', 'Pool', [
        ['Pool', pool === undefined ? text(pg.pool) : { kind: 'ref', text: pool.name, to: poolLink(pool.name) }],
        ['Redundancy', pool === undefined ? undefined : text(redundancyWords(pool))],
        ['Its place', { kind: 'ref', text: 'Show each step in the CRUSH map', to: crushLink({ pg: pg.id }) }],
      ], { placement: 'aside', labelWidth: 96 }),
    ],
  };
}

export const PGS: KindDefinition<PGBody, PGMore> = {
  type: PG_TYPE, listPage: 'list-pg', detailPage: PG_PAGE, nouns: { one: 'Placement group', other: 'PGs with problems' }, icon: 'boxes', identity: 'id', name: (pg) => pg.id,
  columns, defaultSort: { column: 'state', direction: 'ascending' },
  quickFilters: {
    label: 'Placement groups',
    filters: [
      { id: 'stopped', label: 'No I/O', tone: 'error', test: (row) => !row.body.state.split('+').includes('active') },
      { id: 'damaged', label: 'Damaged', tone: 'error', test: (row) => row.body.state.includes('inconsistent') || row.body.state.includes('failed_repair') },
      { id: 'missing', label: 'Copies missing', tone: 'warning', test: (row) => (missing(row) ?? 0) > 0 },
      { id: 'moving', label: 'Moving', tone: 'info', test: (row) => /remapped|backfill|recover/.test(row.body.state) },
    ],
  },
  useMore: usePGMore,
  useDetail: (connection, body, more) => {
    const { bodies } = useRecords<OSDBody>(connection, OSD_TYPE);
    return useMemo(() => (body === undefined || more === undefined ? undefined : pgDetail(body, more, new Map(bodies.map((osd) => [osd.id, osd])))), [body, more, bodies]);
  },
};
