import { useMemo } from 'react';

import { agedState, isStale, type FilesystemBody, type MDSBody, type MgrBody, type MonBody, type PoolBody } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useRecords } from '../data/useRecords';
import { FILESYSTEM_TYPE, MANAGER_TYPE, MDS_TYPE, MONITOR_TYPE, POOL_TYPE } from '../ids';
import { poolLink } from '../links';
import { mono, pairs, status, text } from './cells';
import { nothingMore, type KindDefinition } from './definition';

type State = { readonly label: string; readonly role: 'healthy' | 'error' | 'attention' | 'stopped' | 'info' };

const monState = (mon: MonBody): State => agedState<State>(mon.in_quorum === undefined ? { label: 'Quorum not reported', role: 'info' } : mon.in_quorum ? { label: 'In quorum', role: 'healthy' } : { label: 'Out of quorum', role: 'error' }, isStale(mon, 'mons'));

export const MONITORS: KindDefinition<MonBody> = {
  type: MONITOR_TYPE, listPage: 'list-monitor', detailPage: 'detail-monitor', nouns: { one: 'Monitor', other: 'Monitors' }, icon: 'eye', identity: 'id', name: (mon) => mon.name,
  columns: [
    { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: { page: 'detail-monitor', params: { id: row.id } } }), sort: (row) => row.body.name },
    { id: 'quorum', header: 'Quorum', fit: 'fixed', width: 180, cell: (row) => status(monState(row.body).label, monState(row.body).role), sort: (row) => (row.body.in_quorum === false ? 0 : 1), numeric: true },
    { id: 'rank', header: 'Rank', fit: 'fixed', width: 72, align: 'end', cell: (row) => text(row.body.rank), sort: (row) => row.body.rank, numeric: true },
    { id: 'addrs', header: 'Addresses', fit: 'flex', cell: (row) => mono(row.body.addrs.join(', '), 'The cluster did not report it') },
  ],
  defaultSort: { column: 'quorum', direction: 'ascending' },
  useMore: nothingMore,
  useDetail: (_connection, mon) =>
    useMemo(() => (mon === undefined ? undefined : { state: monState(mon), sections: [pairs('monitor', 'Monitor', [['Quorum', status(monState(mon).label, monState(mon).role)], ['Rank', text(mon.rank)], ['Addresses', mono(mon.addrs.join(', '), 'The cluster did not report it')], ['What it does', text('The monitors keep the maps of the cluster. More than half of them must be in quorum, or no client can work.')]])] }), [mon]),
};

const mgrState = (mgr: MgrBody): State => agedState<State>(mgr.active ? { label: 'Active', role: 'healthy' } : { label: 'Standby', role: 'stopped' }, isStale(mgr, 'mgrs'));

export const MANAGERS: KindDefinition<MgrBody> = {
  type: MANAGER_TYPE, listPage: 'list-manager', detailPage: 'detail-manager', nouns: { one: 'Manager', other: 'Managers' }, icon: 'server-cog', identity: 'id', name: (mgr) => mgr.name,
  columns: [
    { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: { page: 'detail-manager', params: { id: row.id } } }), sort: (row) => row.body.name },
    { id: 'state', header: 'State', fit: 'flex', cell: (row) => status(mgrState(row.body).label, mgrState(row.body).role), sort: (row) => (row.body.active ? 0 : 1), numeric: true },
  ],
  defaultSort: { column: 'state', direction: 'ascending' },
  useMore: nothingMore,
  useDetail: (_connection, mgr) =>
    useMemo(() => (mgr === undefined ? undefined : { state: mgrState(mgr), sections: [pairs('manager', 'Manager', [['State', status(mgrState(mgr).label, mgrState(mgr).role)], ['What it does', text(mgr.active ? 'It collects the statistics and runs the modules, such as the balancer and the autoscaler.' : 'It takes over when the active manager fails.')]])] }), [mgr]),
};

const mdsState = (mds: MDSBody): State => agedState<State>(mds.rank < 0 ? { label: 'Standby', role: 'stopped' } : mds.state === 'up:active' ? { label: 'Active', role: 'healthy' } : { label: mds.state, role: 'attention' }, isStale(mds, 'fs'));

export const METADATA_SERVERS: KindDefinition<MDSBody> = {
  type: MDS_TYPE, listPage: 'list-mds', detailPage: 'detail-mds', nouns: { one: 'Metadata server', other: 'Metadata servers' }, icon: 'folder-tree', identity: 'id', name: (mds) => mds.name,
  columns: [
    { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: { page: 'detail-mds', params: { id: row.id } } }), sort: (row) => row.body.name },
    { id: 'state', header: 'State', fit: 'fixed', width: 160, cell: (row) => status(mdsState(row.body).label, mdsState(row.body).role), sort: (row) => row.body.state },
    { id: 'fs', header: 'File system', fit: 'flex', cell: (row) => (row.body.filesystem === undefined ? { kind: 'none', reason: 'A standby serves none' } : { kind: 'ref', text: row.body.filesystem, to: { page: 'detail-filesystem', params: { id: row.body.filesystem } } }), sort: (row) => row.body.filesystem },
    { id: 'rank', header: 'Rank', fit: 'fixed', width: 72, align: 'end', cell: (row) => (row.body.rank < 0 ? { kind: 'none', reason: 'A standby has no rank' } : text(row.body.rank)), sort: (row) => row.body.rank, numeric: true },
  ],
  defaultSort: { column: 'name', direction: 'ascending' },
  useMore: nothingMore,
  useDetail: (_connection, mds) =>
    useMemo(() => (mds === undefined ? undefined : { state: mdsState(mds), sections: [pairs('mds', 'Metadata server', [['State', text(mds.state)], ['File system', mds.filesystem === undefined ? { kind: 'none', reason: 'A standby serves none' } : { kind: 'ref', text: mds.filesystem, to: { page: 'detail-filesystem', params: { id: mds.filesystem } } }], ['Rank', mds.rank < 0 ? { kind: 'none', reason: 'A standby has no rank' } : text(mds.rank)]])] }), [mds]),
};

export type FilesystemMore = { readonly pool: (id: number) => string | undefined };

function useFilesystemMore(connection: CephConnection): (body: FilesystemBody) => FilesystemMore {
  const pools = useRecords<PoolBody>(connection, POOL_TYPE).bodies;
  return useMemo(() => {
    const names = new Map(pools.map((pool) => [pool.id, pool.name]));
    const more = { pool: (id: number) => names.get(id) };
    return () => more;
  }, [pools]);
}

const fsState = (fs: FilesystemBody): State =>
  agedState<State>(fs.damaged.length > 0 ? { label: `Rank ${fs.damaged.join(', ')} damaged`, role: 'error' } : fs.failed.length > 0 ? { label: `Rank ${fs.failed.join(', ')} has no server`, role: 'error' } : { label: 'Every rank is served', role: 'healthy' }, isStale(fs, 'fs'));
const poolTag = (id: number, more: FilesystemMore) => {
  const name = more.pool(id);
  return name === undefined ? { text: `pool ${id}` } : { text: name, to: poolLink(name) };
};

export const FILESYSTEMS: KindDefinition<FilesystemBody, FilesystemMore> = {
  type: FILESYSTEM_TYPE, listPage: 'list-filesystem', detailPage: 'detail-filesystem', nouns: { one: 'File system', other: 'File systems' }, icon: 'folder', identity: 'id', name: (fs) => fs.name,
  columns: [
    { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: { page: 'detail-filesystem', params: { id: row.id } } }), sort: (row) => row.body.name },
    { id: 'state', header: 'State', fit: 'fixed', width: 200, cell: (row) => status(fsState(row.body).label, fsState(row.body).role) },
    { id: 'data', header: 'Data pools', fit: 'flex', cell: (row) => ({ kind: 'tags', items: row.body.data_pools.map((id) => poolTag(id, row.more)) }) },
    { id: 'metadata', header: 'Metadata pool', fit: 'flex', cell: (row) => ({ kind: 'tags', items: [poolTag(row.body.metadata_pool, row.more)] }) },
    { id: 'ranks', header: 'Ranks', fit: 'fixed', width: 72, align: 'end', cell: (row) => text(row.body.max_mds), sort: (row) => row.body.max_mds, numeric: true },
  ],
  defaultSort: { column: 'name', direction: 'ascending' },
  useMore: useFilesystemMore,
  useDetail: (_connection, fs, more) =>
    useMemo(
      () =>
        fs === undefined || more === undefined
          ? undefined
          : {
              state: fsState(fs),
              sections: [
                pairs('filesystem', 'File system', [
                  ['State', status(fsState(fs).label, fsState(fs).role)],
                  ['Data pools', { kind: 'tags', items: fs.data_pools.map((id) => poolTag(id, more)) }],
                  ['Metadata pool', { kind: 'tags', items: [poolTag(fs.metadata_pool, more)] }],
                  ['Active servers wanted', text(fs.max_mds)],
                ]),
              ],
            },
      [fs, more],
    ),
};
