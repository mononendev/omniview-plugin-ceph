import type { DetailSection } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo } from 'react';

import { counted, formatBytes, formatCount, formatPercent, rateWords, type ClusterBody, type PoolBody, type PoolSurvival, type Ratios, type RuleBody, type Survival } from '../ceph';
import { useAnswer, type Answer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useRecords } from '../data/useRecords';
import { usePoolImages } from '../data/useStorage';
import { poolImagesSection } from './storage';
import type { CephConnection } from '../data/connection';
import { ACTIONS, POOL_PAGE, POOL_TYPE, RULE_TYPE } from '../ids';
import { crushLink, poolLink } from '../links';
import { domainsOf } from '../model/crush';
import { levelName, poolUnknown, poolWarnings, protectionNow, protectionSummary, redundancyWords, type PoolWarning } from '../model/protection';
import { unknownWords } from '../model/freshness';
import { stoppedOf, type Stopped } from '../model/stopped';
import { PoolProtection } from '../parts/PoolProtection';
import { absent, bytes, known, pairs, ratio, status, text } from './cells';
import type { KindColumn, KindDefinition, KindDetail, Row } from './definition';

/** What the page joins to a pool: what it survives, its rule and the warnings that follow. */
export type PoolMore = { readonly survival: PoolSurvival | undefined; readonly rule: RuleBody | undefined; readonly warnings: readonly PoolWarning[]; readonly answer: Answer<Survival>; readonly cluster: ClusterBody | undefined; readonly ratios: Ratios | undefined; readonly stopped: Stopped | undefined };
type PoolRow = Row<PoolBody, PoolMore>;

function usePoolMore(connection: CephConnection): (body: PoolBody) => PoolMore {
  const answer = useAnswer<Survival>(connection, ACTIONS.survival, {});
  const rules = useRecords<RuleBody>(connection, RULE_TYPE).bodies;
  const { cluster } = useCluster(connection.plugin, connection.connection);
  const ratios = cluster?.ratios;
  const { data, state, code, message, retry } = answer;
  return useMemo(() => {
    const byPool = new Map((data?.pools ?? []).map((pool) => [pool.pool, pool]));
    const byRule = new Map(rules.map((rule) => [rule.id, rule]));
    const held = { data, state, code, message, retry };
    const stopped = stoppedOf(cluster?.flags, data?.io_stopped);
    return (body) => {
      const survival = byPool.get(body.id);
      const rule = byRule.get(body.crush_rule);
      return { survival, rule, ratios, cluster, stopped, answer: held, warnings: poolWarnings(body, survival, rule, ratios, stopped) };
    };
  }, [data, state, code, message, retry, rules, ratios, cluster]);
}

const domainText = (row: PoolRow): string => (row.more.rule === undefined ? '' : domainsOf(row.more.rule).filter((domain, i, all) => domain !== all[i - 1]).map(levelName).join(', then '));

const columns: ReadonlyArray<KindColumn<PoolRow>> = [
  { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: poolLink(row.body.name) }), sort: (row) => row.body.name },
  {
    id: 'protection', header: 'Protection now', fit: 'fixed', width: 236,
    cell: (row) => {
      const summary = protectionNow(row.more.survival, row.more.stopped);
      return status(summary.label, summary.role, summary.tip);
    },
    sort: (row) => ({ error: 0, attention: 1, info: 2 })[protectionSummary(row.more.survival).role as 'error'] ?? 3, numeric: true,
  },
  { id: 'copies', header: 'Copies / needed', fit: 'fixed', width: 120, cell: (row) => ({ kind: 'text', text: `${row.body.type === 'erasure' && row.body.k !== undefined && row.body.m !== undefined ? `${row.body.k}+${row.body.m}` : row.body.size} / ${row.body.min_size}`, tip: redundancyWords(row.body) }), sort: (row) => row.body.size, numeric: true },
  { id: 'domain', header: 'Rule spreads over', fit: 'fixed', width: 132, cell: (row) => text(domainText(row), 'The rule was not read'), sort: domainText },
  { id: 'rule', header: 'Rule', fit: 'flex', cell: (row) => (row.body.rule_name === undefined ? text(row.body.crush_rule) : { kind: 'ref', text: row.body.rule_name, to: crushLink({ rule: row.body.rule_name }) }), sort: (row) => row.body.rule_name },
  {
    id: 'used', header: 'Used', fit: 'fixed', width: 120,
    cell: ({ body, more: { ratios } }) => ratio(body.percent_used, `Used by ${body.name}`, body, 'pool_usage', ratios === undefined ? undefined : [{ at: ratios.nearfull, tone: 'warning' }, { at: ratios.backfillfull, tone: 'error' }]),
    sort: (row) => row.body.percent_used, numeric: true,
  },
  { id: 'stored', header: 'Stored', fit: 'fixed', width: 88, align: 'end', cell: (row) => bytes(row.body.stored, row.body, 'pool_usage'), sort: (row) => row.body.stored, numeric: true },
  { id: 'avail', header: 'Room left', fit: 'fixed', width: 88, align: 'end', cell: (row) => bytes(row.body.max_avail, row.body, 'pool_usage'), sort: (row) => row.body.max_avail, numeric: true },
  { id: 'pgs', header: 'PGs', fit: 'fixed', width: 64, align: 'end', cell: (row) => text(formatCount(row.body.pg_num)), sort: (row) => row.body.pg_num, numeric: true },
  { id: 'autoscale', header: 'Autoscaler', fit: 'fixed', width: 88, cell: (row) => known(row.body.autoscale_mode, row.body, 'autoscale'), sort: (row) => row.body.autoscale_mode, hidden: true },
  {
    id: 'warnings', header: 'Warnings', fit: 'fixed', width: 116,
    cell: (row) => {
      const worst = row.more.warnings.filter((warning) => warning.severity === 'warning').length;
      const unknown = poolUnknown(row.body, row.more.survival, row.more.rule, row.more.ratios);
      if (row.more.warnings.length === 0 && unknown.length > 0) return { kind: 'text', text: 'Not known', tip: unknownWords(unknown) };
      return row.more.warnings.length === 0 ? { kind: 'none', reason: 'No warning' } : { kind: 'finding', worst: worst > 0 ? 'warning' : 'info', count: worst > 0 ? worst : row.more.warnings.length };
    },
    sort: (row) => 100 * row.more.warnings.filter((warning) => warning.severity === 'warning').length + row.more.warnings.length, numeric: true,
  },
];

/** Ceph writes a quota of 0 for no quota. */
const quotaWords = ({ quota_max_bytes: size = 0, quota_max_objects: objects = 0 }: PoolBody): string => [...(size === 0 ? [] : [formatBytes(size)]), ...(objects === 0 ? [] : [counted(objects, 'object')])].join(', ') || 'None';

const ioWords = (size: number | undefined, ops: number | undefined): string | undefined =>
  size === undefined && ops === undefined ? undefined : [...(size === undefined ? [] : [rateWords(size, 'bytes')]), ...(ops === undefined ? [] : [rateWords(ops, 'ops')])].join(', ');

export function poolDetail(pool: PoolBody, more: PoolMore, images?: DetailSection): KindDetail {
  const summary = protectionNow(more.survival, more.stopped);
  const { autoscale } = pool;
  return {
    ...(summary.role === 'progress' ? {} : { state: { label: summary.label, role: summary.role } }),
    facts: [redundancyWords(pool), `pool ${pool.id}`],
    sections: [
      pairs('placement', 'Placement', [
        ['Rule', pool.rule_name === undefined ? text(pool.crush_rule) : { kind: 'ref', text: pool.rule_name, to: crushLink({ rule: pool.rule_name }) }],
        ['Rule spreads over', text(more.rule === undefined ? undefined : domainsOf(more.rule).map(levelName).join(', then '), 'The rule was not read')],
        ['Where it is now', { kind: 'ref', text: 'Show in the CRUSH map', to: crushLink({ pool: pool.name }) }],
        ['Erasure profile', pool.ec_profile === undefined ? undefined : text(pool.ec_profile)],
      ], { placement: 'aside' }),
      pairs('capacity', 'Capacity', [
        ['Stored by clients', bytes(pool.stored, pool, 'pool_usage')],
        ['Used with all copies', bytes(pool.used, pool, 'pool_usage')],
        ['Room left', bytes(pool.max_avail, pool, 'pool_usage')],
        ['Used', pool.percent_used === undefined ? absent(pool, 'pool_usage') : text(formatPercent(100 * pool.percent_used))],
        ['Objects', known(pool.objects === undefined ? undefined : formatCount(pool.objects), pool, 'pool_usage')],
        ['Quota', text(quotaWords(pool))],
      ]),
      pairs('pgs', 'Placement groups', [
        ['Placement groups', text(pool.pgp_num === pool.pg_num ? formatCount(pool.pg_num) : `${formatCount(pool.pg_num)}, placed as ${formatCount(pool.pgp_num)}`)],
        ['Autoscaler', known(pool.autoscale_mode, pool, 'autoscale')],
        ['It suggests', autoscale?.pg_num_final === undefined ? absent(pool, 'autoscale') : text(autoscale.pg_num_final === pool.pg_num ? 'No change' : formatCount(autoscale.pg_num_final))],
        ['Bulk data', autoscale?.bulk === undefined ? undefined : text(autoscale.bulk ? 'yes' : 'no')],
      ]),
      pairs('io', 'Client I/O', [
        ['Read', known(ioWords(pool.io?.read_bytes_sec, pool.io?.read_ops_sec), pool, 'pool_io')],
        ['Write', known(ioWords(pool.io?.write_bytes_sec, pool.io?.write_ops_sec), pool, 'pool_io')],
        ['Recovery', pool.recovery?.bytes_sec === undefined ? undefined : text(rateWords(pool.recovery.bytes_sec, 'bytes'))],
      ]),
      { kind: 'tags', id: 'flags', title: 'Applications and flags', items: [...pool.applications.map((name) => ({ key: 'application', value: name })), ...pool.flags.map((name) => ({ key: name }))], placement: 'aside' },
      ...(images === undefined ? [] : [images]),
    ],
    counts: { protection: more.warnings.filter((warning) => warning.severity === 'warning').length },
    tabs: { protection: { kind: 'custom', content: <PoolProtection pool={pool} rule={more.rule} survival={more.survival} answer={more.answer} cluster={more.cluster} warnings={more.warnings} /> } },
  };
}

export const POOLS: KindDefinition<PoolBody, PoolMore> = {
  type: POOL_TYPE, listPage: 'list-pool', detailPage: POOL_PAGE, nouns: { one: 'Pool', other: 'Pools' }, icon: 'layers', identity: 'name', name: (pool) => pool.name,
  columns, defaultSort: { column: 'protection', direction: 'ascending' },
  useMore: usePoolMore,
  firstTab: { id: 'protection', label: 'Protection', icon: 'shield-check' },
  useDetail: (connection, body, more) => {
    // Only a pool that has the application rbd is asked about its images: nothing else would be read.
    const { answer, totals } = usePoolImages(connection, body?.applications.includes('rbd') === true ? body.name : undefined);
    const { state, message } = answer;
    const images = useMemo(() => (body?.applications.includes('rbd') === true ? poolImagesSection({ state, message, totals }) : undefined), [body, state, message, totals]);
    return useMemo(() => (body === undefined || more === undefined ? undefined : poolDetail(body, more, images)), [body, more, images]);
  },
};
