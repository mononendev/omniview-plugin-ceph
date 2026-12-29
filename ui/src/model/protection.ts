import type { StatusRole } from '@omniviewdev/kit';

import { counted, formatBytes, formatCount, formatPercent, isStale, pluralOf, type PoolBody, type PoolSurvival, type Protection, type Ratios, type Reliability, type RuleBody } from '../ceph';
import { domainsOf } from './crush';
import type { Stopped } from './stopped';

/** "OSD", "host", "rack": a level as a person writes it. */
export const levelName = (type: string): string => (type === 'osd' ? 'OSD' : type);
const plural = (type: string): string => pluralOf(levelName(type));

/** "hosts", "racks, then hosts": the levels of a rule in the order of its steps. */
export const domainWords = (domains: readonly string[]): string => domains.filter((domain, i) => domain !== domains[i - 1]).map(plural).join(', then ');

/** How far a prediction can be trusted, or undefined when the engine agrees with the cluster on every placement group. */
export function doubtWords(reliability: Reliability, reason?: string): string | undefined {
  if (reliability === 'verified') return undefined;
  const why = reason === undefined || reason === '' ? '' : `: ${reason}`;
  return reliability === 'unverified' ? `Not confirmed by the cluster${why}` : `Unreliable${why}`;
}

export type Told = { readonly label: string; readonly role: StatusRole };

/** A result with the doubt that belongs to it. A good result that is not sure is never told as one: it loses its colour and says why. */
export function qualified(told: Told, reliability: Reliability, approximate: boolean): Told {
  const word = reliability === 'unreliable' ? 'unreliable' : reliability === 'unverified' ? 'unconfirmed' : approximate ? 'approximate' : undefined;
  return word === undefined ? told : { label: `${told.label} (${word})`, role: told.role === 'healthy' ? 'info' : told.role };
}

const lower = (sentence: string): string => (sentence.startsWith('I/O') ? sentence : `${sentence.charAt(0).toLowerCase()}${sentence.slice(1)}`);

/** The loss of the disks of the worst group of a level. While a flag stops client I/O, nothing is told as going on. */
export const lossWords = (level: Protection, reliability: Reliability, stopped?: Stopped): Told => (level.error === undefined && level.verdict !== 'uncertain' ? qualified(verdictWords(level, stopped), reliability, level.approximate) : verdictWords(level, stopped));

function verdictWords(level: Protection, stopped?: Stopped): Told {
  if (level.error !== undefined) return { label: 'Unknown', role: 'info' };
  switch (level.verdict) {
    case 'survives':
      return stopped === undefined ? { label: 'I/O continues', role: 'healthy' } : { label: `No change, ${lower(stopped.now)}`, role: 'attention' };
    case 'uncertain':
      return { label: 'Not certain', role: 'info' };
    case 'io_stops':
      if (stopped !== undefined) return { label: level.uncertain > 0 ? 'Below min_size, or worse' : 'Below min_size, data is safe', role: 'attention' };
      return { label: level.uncertain > 0 ? 'I/O stops, or worse' : 'I/O stops, data is safe', role: 'attention' };
    case 'data_lost':
      return { label: 'Data is lost', role: 'error' };
    default:
      return { label: 'Unknown', role: 'info' };
  }
}

/** Where the copies or chunks of the placement groups lie on a level: "2 different hosts", or "1 to 2 different hosts" when they differ. */
export function spreadWords(level: Protection): string {
  const first = level.spread[0];
  const last = level.spread[level.spread.length - 1];
  if (first === undefined || last === undefined) return 'Unknown';
  const range = first.groups === last.groups ? String(first.groups) : `${first.groups} to ${last.groups}`;
  return `${range} ${last.groups === 1 ? levelName(level.name) : plural(level.name)}${level.uncertain > 0 ? ' if clean' : ''}`;
}

type Doubt = Pick<Protection, 'uncertain' | 'uncertain_reason' | 'availability_error'>;

/** Why a result is not certain. */
export function uncertainWords({ uncertain, uncertain_reason: reason, availability_error: unavailable }: Doubt): string {
  if (unavailable !== undefined) return `It cannot be told whether I/O goes on: ${unavailable}`;
  // Every placement group may be clean, by data that is not current.
  if (uncertain === 0) return `What happens is not certain${reason === undefined ? '' : `: ${reason}`}`;
  return `${counted(uncertain, 'placement group')} ${uncertain === 1 ? 'is' : 'are'} not known to be complete${reason === undefined ? '' : ` (${reason})`}, so what ${uncertain === 1 ? 'it survives' : 'they survive'} is not certain`;
}

/** Where the copies are, as a sentence, or nothing when no placement group is known to be clean. */
export const spreadSentence = (level: Protection): string => (level.spread.length === 0 ? '' : `Each placement group is on ${spreadWords(level)}. `);

/** The worst case of a level in one sentence. */
export function worstWords(level: Protection, erasure: boolean): string {
  if (level.error !== undefined) return level.error;
  const held = erasure ? 'too many chunks' : 'every copy';
  if (level.verdict === 'data_lost') return `${counted(level.pgs_lose_data, 'placement group')} of ${formatCount(level.pgs)} ${level.pgs_lose_data === 1 ? 'keeps' : 'keep'} ${held} on ${level.worst_group}`;
  if (level.verdict === 'io_stops') return `${counted(level.pgs_lose_availability, 'placement group')} of ${formatCount(level.pgs)} ${level.pgs_lose_availability === 1 ? 'falls' : 'fall'} below min_size without ${level.worst_group}`;
  if (level.verdict === 'uncertain') return level.availability_error === undefined ? `${counted(level.uncertain, 'placement group')} of ${formatCount(level.pgs)} ${level.uncertain === 1 ? 'is' : 'are'} not known to be complete` : uncertainWords(level);
  return `No single ${levelName(level.name)} is needed${level.approximate_reason === undefined ? '' : `, but this is approximate: ${level.approximate_reason}`}`;
}

export type ProtectionSummary = { readonly label: string; readonly role: StatusRole; readonly tip: string };

/** What a list and a header say of a pool: that a flag stops its I/O now, and only then what it survives. */
export function protectionNow(pool: PoolSurvival | undefined, stopped: Stopped | undefined): ProtectionSummary {
  const summary = protectionSummary(pool);
  return stopped === undefined ? summary : { label: stopped.now, role: 'error', tip: `${stopped.flags} set. When that is ended: ${summary.label.charAt(0).toLowerCase()}${summary.label.slice(1)}.` };
}

/** The answer to "what does this pool survive" for a list: the highest level of which one can be lost with I/O going on. */
export function protectionSummary(pool: PoolSurvival | undefined): ProtectionSummary {
  if (pool === undefined) return { label: 'Not computed', role: 'info', tip: 'The answer is not there yet.' };
  if (pool.error !== undefined) return { label: 'Not computed', role: 'info', tip: pool.error };
  const levels = pool.protections.filter((level) => level.kind === 'crush' && level.error === undefined);
  if (levels.length === 0) return { label: 'Not computed', role: 'info', tip: pool.protections[0]?.error ?? 'The CRUSH map has no level to compute.' };
  const best = levels.findLast((level) => level.verdict === 'survives');
  const bad = levels.find((level) => level.verdict === 'io_stops' || level.verdict === 'data_lost');
  const vague = levels.find((level) => level.verdict === 'uncertain');
  const doubt = doubtWords(pool.reliability);
  const said = [
    ...(best === undefined ? [] : [`I/O continues without any one ${levelName(best.name)}`]),
    ...(vague === undefined ? [] : [uncertainWords(vague)]),
    ...(bad === undefined ? [] : [`The disks of one ${levelName(bad.name)} lost: ${verdictWords(bad).label.toLowerCase()}`]),
    ...(best?.approximate_reason === undefined ? [] : [`Approximate: ${best.approximate_reason}`]),
    ...(doubt === undefined ? [] : [doubt]),
  ];
  let told: Told;
  if (best !== undefined) told = { label: `Survives 1 ${levelName(best.name)}`, role: best.name === 'osd' && levels.length > 1 ? 'attention' : 'healthy' };
  else if (bad !== undefined && bad === levels[0]) told = { label: `No ${levelName(bad.name)} can fail`, role: 'error' };
  else return { label: 'Not certain', role: bad === undefined ? 'info' : 'attention', tip: `${said.join('. ')}.` };
  return { ...qualified(told, pool.reliability, best?.approximate ?? false), tip: `${said.join('. ')}.` };
}

/** What cannot be said of a pool, because it was not read or not computed. Without a warning, a pool is well only when this is empty. */
export function poolUnknown(pool: PoolBody, survival: PoolSurvival | undefined, rule: RuleBody | undefined, ratios: Ratios | undefined): readonly string[] {
  return [
    ...(survival === undefined || survival.error !== undefined || survival.protections.every((level) => level.error !== undefined) ? ['what it survives'] : []),
    ...(rule === undefined ? ['what its rule asks for'] : []),
    ...(pool.percent_used === undefined || ratios === undefined || isStale(pool, 'pool_usage') ? ['how full it is'] : []),
  ];
}

export type PoolWarning = { readonly code: string; readonly severity: 'warning' | 'info'; readonly title: string; readonly reason: string };

/** What an administrator should know of a pool, each with its reason. It says only what the records and the answers hold. */
export function poolWarnings(pool: PoolBody, survival: PoolSurvival | undefined, rule: RuleBody | undefined, ratios: Ratios | undefined, stopped?: Stopped): readonly PoolWarning[] {
  const out: PoolWarning[] = stopped === undefined ? [] : [{ code: 'paused', severity: 'warning', title: stopped.title, reason: `${stopped.flags} set for the whole cluster, so this pool does not serve them either.` }];
  const erasure = pool.type === 'erasure';
  const part = erasure ? 'chunks' : 'copies';
  const domains = rule === undefined ? [] : domainsOf(rule);
  const levels = (survival?.protections ?? []).filter((level) => level.kind === 'crush' && level.error === undefined);
  const domain = domains.length === 1 ? levels.find((level) => level.name === domains[0]) : undefined;

  const host = levels.find((level) => level.name === 'host');
  if (host !== undefined && host.verdict === 'data_lost' && domain?.name !== 'host') {
    const rest = domains.length === 0 ? '' : ` The rule spreads ${part} over ${domainWords(domains)}, so it can put several on one host.`;
    out.push({
      code: 'host_gap', severity: 'warning', title: `The disks of one host hold too many ${part}`,
      reason: `${counted(host.pgs_lose_data, 'placement group')} of ${formatCount(host.pgs)} ${host.pgs_lose_data === 1 ? 'loses' : 'lose'} data if the disks of ${host.worst_group} are lost.${rest}`,
    });
  }
  const osd = levels.find((level) => level.name === 'osd');
  if (osd !== undefined && (osd.verdict === 'data_lost' || osd.verdict === 'io_stops') && pool.size > 1) {
    out.push(
      osd.verdict === 'data_lost'
        ? { code: 'one_disk', severity: 'warning', title: `One disk holds the last ${part}`, reason: `${worstWords(osd, erasure)}. If that disk is lost now, their data is lost.` }
        : { code: 'one_osd', severity: 'warning', title: 'I/O stops when one more OSD goes away', reason: `${worstWords(osd, erasure)}: they have no spare ${erasure ? 'chunk' : 'copy'} above min_size ${pool.min_size} now.` },
    );
  }
  if (osd !== undefined && osd.uncertain > 0) {
    out.push({ code: 'uncertain', severity: 'warning', title: 'The protection of some placement groups is not certain', reason: `${uncertainWords(osd)}.` });
  }
  if (domain !== undefined) {
    const short = domain.spread.filter((entry) => entry.groups < pool.size).reduce((sum, entry) => sum + entry.pgs, 0);
    if (short > 0) {
      out.push({
        code: 'domain_short', severity: 'warning', title: `Not every placement group is on ${pool.size} ${plural(domain.name)}`,
        reason: `The rule asks for ${pool.size} different ${plural(domain.name)}, one for each of the ${part}. ${counted(short, 'placement group')} of ${formatCount(domain.pgs)} ${short === 1 ? 'is' : 'are'} on fewer: OSDs of the others are down, or there are too few ${plural(domain.name)} that the rule can use.`,
      });
    }
  }
  if (!erasure && pool.size === 1) {
    out.push({ code: 'size_one', severity: 'warning', title: 'There is only one copy', reason: 'With size 1, the loss of one disk loses its data.' });
  } else if (!erasure && pool.min_size === 1) {
    out.push({
      code: 'min_size_one', severity: 'warning', title: 'Writes go on with one copy',
      reason: `With min_size 1, a client can write while a single copy is left. If its disk is lost before the others are rebuilt, those writes are lost.`,
    });
  } else if (!erasure && pool.size === 2) {
    out.push({ code: 'size_two', severity: 'info', title: 'There are only two copies', reason: 'After one disk is lost, the other copy is the only one until the rebuild ends.' });
  }
  if (erasure && pool.k !== undefined && pool.min_size <= pool.k) {
    out.push({
      code: 'min_size_k', severity: 'warning', title: 'Writes go on with no spare chunk',
      reason: `min_size ${pool.min_size} is not above k=${pool.k}: a client can write when the loss of one more chunk loses data.`,
    });
  }
  if (pool.percent_used !== undefined && ratios !== undefined && pool.percent_used >= ratios.nearfull) {
    out.push({
      code: 'full', severity: 'warning', title: `${formatPercent(100 * pool.percent_used)} of the space it can use is used`,
      reason: `The fullest OSD that the rule can use bounds the pool. Writes stop when an OSD passes the full ratio of ${formatPercent(100 * ratios.full)}.`,
    });
  }
  if (pool.quota_max_bytes !== undefined && pool.stored !== undefined && pool.quota_max_bytes > 0 && pool.stored >= 0.8 * pool.quota_max_bytes) {
    out.push({
      code: 'quota', severity: 'warning', title: 'The quota is nearly used',
      reason: `${formatBytes(pool.stored)} of the ${formatBytes(pool.quota_max_bytes)} that the quota allows are stored. Writes stop at the quota.`,
    });
  }
  const { autoscale } = pool;
  if (autoscale?.would_adjust === true) {
    const target = autoscale.pg_num_final ?? autoscale.pg_num_ideal;
    out.push({
      code: 'autoscale', severity: 'info', title: `The autoscaler ${pool.autoscale_mode === 'on' ? 'will change' : 'would change'} the number of placement groups`,
      reason: `The pool has ${formatCount(pool.pg_num)}${target === undefined ? '' : `; ${formatCount(target)} fit its data`}. ${pool.autoscale_mode === 'on' ? 'The mode is on: Ceph changes it by itself, and data moves.' : `The mode is ${pool.autoscale_mode ?? 'not reported'}: Ceph does not change it by itself.`}`,
    });
  }
  if (pool.pgp_num !== pool.pg_num) {
    out.push({
      code: 'pgp', severity: 'info', title: 'A change of the number of placement groups is not finished',
      reason: `pg_num is ${formatCount(pool.pg_num)} and pgp_num is ${formatCount(pool.pgp_num)}: Ceph places data by pgp_num and moves it until both are equal.`,
    });
  }
  if (pool.applications.length === 0) {
    out.push({ code: 'application', severity: 'info', title: 'No application is set', reason: 'Ceph warns about a pool with data and no application tag (rbd, cephfs or rgw).' });
  }
  return out;
}

/** "3 copies, I/O needs 2", "4 + 2 chunks, I/O needs 5". */
export const redundancyWords = (pool: Pick<PoolBody, 'type' | 'size' | 'min_size' | 'k' | 'm'>): string =>
  pool.type === 'erasure'
    ? `${pool.k === undefined || pool.m === undefined ? pool.size : `${pool.k} + ${pool.m}`} chunks, I/O needs ${pool.min_size}`
    : `${pool.size} ${pool.size === 1 ? 'copy' : 'copies'}, I/O needs ${pool.min_size}`;
