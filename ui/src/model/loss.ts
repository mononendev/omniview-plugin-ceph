import { counted, type LossMode, type LossReport, type PoolLoss, type Verdict } from '../ceph';
import { qualified, type Told } from './protection';
import { namesOf } from './shelves';
import type { Stopped } from './stopped';

/** What is chosen to fail: buckets by name, OSDs by id, shelves by id, and hosts whose disks are lost. */
export type Chosen = { readonly buckets: ReadonlySet<string>; readonly osds: ReadonlySet<number>; readonly shelves: ReadonlySet<string>; readonly behind: ReadonlySet<string> };

export const isLossMode = (text: string | undefined): text is LossMode => text === 'outage' || text === 'permanent';

/** What is chosen, from the address of the page. Text that names nothing is left out. */
export function chosenOf(params: Readonly<Record<string, string | undefined>>): Chosen {
  const list = (text: string | undefined): string[] => (text ?? '').split(',').filter((part) => part !== '');
  return {
    buckets: new Set(list(params.buckets)),
    osds: new Set(list(params.osds).filter((part) => /^\d+$/.test(part)).map(Number)),
    shelves: new Set(list(params.shelves)),
    behind: new Set(list(params.behind)),
  };
}

/** What one pool is told by, for the loss that is simulated. */
export function poolVerdict(pool: PoolLoss, mode: LossMode, stopped?: Stopped, gaps: Gaps = NO_GAPS): Told {
  const told = verdictFor(pool, mode, stopped);
  return told.role === 'healthy' && (gaps.others || gaps.aged) ? { label: `${told.label} (${gaps.others ? 'not all known' : 'old data'})`, role: 'info' } : told;
}

function verdictFor(pool: PoolLoss, mode: LossMode, stopped?: Stopped): Told {
  if (pool.error !== undefined) return { label: 'Not computed', role: 'info' };
  // Told before I/O that stops: it is the worse of the two.
  if (mode === 'permanent' && pool.verdict !== 'data_lost' && pool.uncertain_all_lost > 0) return { label: 'Data can be lost', role: 'error' };
  if (mode === 'permanent' && pool.verdict !== 'data_lost' && pool.down_may_need !== undefined) return { label: 'Data may be lost', role: 'error' };
  if (pool.verdict === 'may_lose_data') return { label: 'Data can be lost', role: 'error' };
  if (pool.verdict === 'uncertain' && pool.uncertain_all_lost > 0) return { label: stopped === undefined ? 'I/O can stop' : 'Can fall below min_size', role: 'attention' };
  return pool.verdict === 'uncertain' ? { label: 'Not certain', role: 'info' } : qualified(verdictOf(pool, mode, stopped), pool.reliability, pool.approximate);
}

function verdictOf(pool: PoolLoss, mode: LossMode, stopped: Stopped | undefined): Told {
  const down = pool.already_unavailable + pool.already_no_data > 0;
  switch (pool.verdict) {
    case 'data_lost':
      return { label: 'Data is lost', role: 'error' };
    case 'io_stops':
      if (stopped !== undefined) return { label: mode === 'outage' ? 'Below min_size until they return' : 'Below min_size until rebuilt', role: 'attention' };
      return { label: mode === 'outage' ? 'I/O stops until they return' : 'I/O stops until rebuilt', role: 'attention' };
    default:
      if (stopped !== undefined) return { label: `No change, ${stopped.now.replace(/^[RW]/, (first) => first.toLowerCase())}`, role: 'attention' };
      return down ? { label: 'No change, I/O is stopped now', role: 'attention' } : { label: 'I/O continues', role: 'healthy' };
  }
}

const names = (pools: readonly PoolLoss[]): string => {
  const first = pools.slice(0, 3).map((pool) => pool.name).join(', ');
  return pools.length > 3 ? `${first} and ${pools.length - 3} more` : first;
};

/** Some placement groups of the pool are not known to be clean. */
const isVague = (pool: PoolLoss): boolean => pool.error === undefined && pool.uncertain > 0;

/** The result is not certain although no placement group is: the data is not current, or whether I/O goes on could not be computed. */
const isDated = (pool: PoolLoss): boolean => pool.error === undefined && pool.verdict === 'uncertain' && pool.uncertain === 0;
const datedTitle = (pools: readonly PoolLoss[]): string => `What happens to ${names(pools)} is not certain`;
const datedWhy = (pools: readonly PoolLoss[]): string => [...new Set(pools.map((pool) => pool.availability_error ?? pool.uncertain_reason ?? 'the backend gives no reason'))].join('; ');

/** The lost OSDs that are in and that Ceph does not mark out by itself: nothing of them is rebuilt until a person marks them out. */
export const leftIn = (report: LossReport): number => (report.recovery === undefined ? 0 : Math.max(0, report.recovery.mark_out.in - report.recovery.mark_out.automatic));

/** What a result does not cover: OSDs that may be on the chosen disks too, and what has changed since the data was read. */
export type Gaps = { readonly others: boolean; readonly aged: boolean };
const NO_GAPS: Gaps = { others: false, aged: false };

export type Headline = { readonly tone: 'success' | 'warning' | 'error' | 'info'; readonly title: string; readonly text: string };

/**
 * The result in one sentence and what it means. While a flag stops client I/O, the loss of data stays the headline, and everything else is told under what is true now: that nothing is served, with or without this failure.
 */
export function headline(report: LossReport, stopped?: Stopped, gaps: Gaps = NO_GAPS): Headline {
  const told = lossHeadline(report, gaps);
  if (stopped === undefined) return told;
  if (told.tone === 'error') return { ...told, text: `${told.text} ${stopped.now} in every pool, with or without this failure.` };
  const rest = told.tone === 'success' || told.title.startsWith('I/O continues') ? `this failure stops the I/O of no pool that was computed.${told.text.replace(/^Every placement group[^.]*\./, '')}` : `${told.title.replace(/^[A-HJ-Z]/, (first) => first.toLowerCase())}. ${told.text}`;
  return { tone: 'warning', title: `${stopped.now}, with or without this failure`, text: `When the pause is ended: ${rest}` };
}

/** Placement groups that do not work now, or not fully, and may need a disk that is lost. Without a name, the OSD is one that is not known to be there. */
export const needWords = (pgs: number, osds: readonly number[]): string =>
  `${counted(pgs, 'placement group')} ${pgs === 1 ? 'is not active or misses' : 'are not active or miss'} objects, and may need ${osds.length === 0 ? 'an OSD on these disks that is not known' : namesOf(osds, 4)}`;

function lossHeadline(report: LossReport, gaps: Gaps): Headline {
  if (report.pools.length === 0) return { tone: 'info', title: 'There is no pool to compute', text: 'The cluster has no pool, or its pools were not read, so nothing is said of a loss.' };
  const having = (verdict: Verdict): readonly PoolLoss[] => report.pools.filter((pool) => pool.verdict === verdict);
  const unknown = report.pools.filter((pool) => pool.error !== undefined);
  // Only then is there nothing that the result does not know.
  const sure = !gaps.others && !gaps.aged && report.pools.every((pool) => pool.error === undefined && pool.uncertain === 0 && pool.verdict !== 'uncertain' && pool.reliability === 'verified' && !pool.approximate);
  const lost = having('data_lost');
  // Data that can be lost is told before I/O that stops, so the verdict alone does not say that groups besides those of old data stop.
  const stopped = report.pools.filter((pool) => pool.verdict === 'io_stops' || (pool.verdict === 'may_lose_data' && pool.pgs_lose_availability > pool.pgs_lose_data));
  const vague = report.pools.filter(isVague);
  const dated = report.pools.filter(isDated);
  const bare = report.pools.filter((pool) => pool.error === undefined && pool.uncertain_all_lost > 0);
  const naked = bare.reduce((sum, pool) => sum + pool.uncertain_all_lost, 0);
  // None of these is among those that lose their data; they can be among those that stop I/O.
  const more = naked === 0 ? '' : ` Without these disks, nothing shows that the data of ${counted(naked, lost.length > 0 ? 'more placement group' : 'placement group')} is complete.`;
  const worse = `${vague.length === 0 ? '' : ` It can be worse: ${names(vague)} ${vague.length === 1 ? 'has' : 'have'} placement groups that are uncertain.`}${dated.length === 0 ? '' : ` ${datedTitle(dated)}: ${datedWhy(dated)}.`}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`;
  const waiting = report.mode === 'permanent' ? report.pools.flatMap((pool) => (pool.error === undefined && pool.down_may_need !== undefined ? [pool.down_may_need] : [])) : [];
  const downPGs = waiting.reduce((sum, part) => sum + part.pgs, 0);
  const need = needWords(downPGs, [...new Set(waiting.flatMap((part) => part.osds))].sort((a, b) => a - b));
  const also = downPGs === 0 ? '' : ` ${need}.`;
  const caveat = `${more}${also}${worse}`;
  if (lost.length > 0) {
    const pgs = lost.reduce((sum, pool) => sum + pool.pgs_lose_data, 0);
    return { tone: 'error', title: `Data is lost in ${counted(lost.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(lost)} ${pgs === 1 ? 'keeps' : 'keep'} too few copies or chunks.${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until the data is rebuilt.`}${caveat}` };
  }
  // The backend found the loss in data that is not current: it proves no loss now.
  const before = having('may_lose_data').filter((pool) => pool.pgs_lose_data > 0);
  if (report.mode === 'permanent' && (naked > 0 || before.length > 0)) {
    const were = before.reduce((sum, pool) => sum + pool.pgs_lose_data, 0);
    const why = [
      ...(naked === 0 ? [] : [`Without these disks, nothing shows that the data of ${counted(naked, 'placement group')} of ${names(bare)} is complete.`]),
      ...(were === 0 ? [] : [`${counted(were, 'placement group')} of ${names(before)} kept too few copies or chunks without these disks when the data was read, which is not current now.`]),
    ];
    return {
      tone: 'error', title: `Data can be lost in ${counted(new Set([...bare, ...before]).size, 'pool')}`,
      text: `${why.join(' ')}${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until enough copies are rebuilt.`}${also}${worse}`,
    };
  }
  if (downPGs > 0) {
    return {
      tone: 'error', title: `Data may be lost: ${need}`,
      text: `Nothing shows that ${downPGs === 1 ? 'its' : 'their'} data is anywhere else. Get ${downPGs === 1 ? 'it' : 'them'} to work again before any of these disks is given up.${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until enough copies are rebuilt.`}${worse}`,
    };
  }
  if (stopped.length > 0) {
    const pgs = stopped.reduce((sum, pool) => sum + pool.pgs_lose_availability, 0);
    const back = report.mode === 'outage' ? 'No data is lost: I/O goes on when the OSDs are back.' : `${sure ? 'No data is lost: ' : ''}I/O goes on when enough copies are rebuilt${leftIn(report) > 0 ? ', which does not start by itself' : ''}.${sure ? '' : ' Whether data is lost too is not certain.'}`;
    return { tone: 'warning', title: `I/O stops in ${counted(stopped.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(stopped)} ${pgs === 1 ? 'falls' : 'fall'} below min_size. ${back}${caveat}` };
  }
  if (unknown.length === report.pools.length && report.pools.length > 0) return { tone: 'info', title: 'No pool could be computed', text: caveat.trim() };
  if (naked > 0) {
    const others = vague.length > bare.length ? ` More placement groups are uncertain, in ${counted(vague.length, 'pool')}: ${names(vague)}.` : '';
    return {
      tone: 'warning', title: `${counted(naked, 'placement group')} can stop until the OSDs are back`,
      text: `They are of ${names(bare)}. I/O to them can stop until the OSDs are back: without these disks, nothing shows that their data is complete.${others}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`,
    };
  }
  const known = report.pools.filter((pool) => pool.error === undefined);
  if (known.every((pool) => pool.verdict === 'uncertain' && pool.uncertain === pool.pgs)) return { tone: 'warning', title: 'It is not known what happens', text: `No placement group is known to be clean, so nothing can be said of ${names(known)}.${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}` };
  const open = notKnown(report, gaps);
  const first = open[0];
  if (first !== undefined) return { tone: first.tone, title: first.title, text: `${open.flatMap((gap, i) => (i === 0 || gap.toldBelow !== true ? [gap.text] : [])).join(' ')} By what is known, no ${report.pools.some((pool) => pool.uncertain > 0) ? 'other ' : ''}placement group falls below min_size.` };
  return { tone: 'success', title: 'I/O continues in every pool', text: 'Every placement group that serves I/O now keeps at least min_size copies or chunks.' };
}

/** What a result without harm does not know, the most important first. Only when there is nothing of it may the result be told as good. */
function notKnown(report: LossReport, gaps: Gaps): ReadonlyArray<{ readonly tone: 'warning' | 'info'; readonly title: string; readonly text: string; /** The page tells it under the headline as well. */ readonly toldBelow?: boolean }> {
  const pools = report.pools.filter((pool) => pool.error === undefined);
  const vague = pools.filter(isVague);
  const dated = pools.filter(isDated);
  const pgs = vague.reduce((sum, pool) => sum + pool.uncertain, 0);
  const failed = report.pools.filter((pool) => pool.error !== undefined);
  const against = pools.filter((pool) => pool.reliability === 'unreliable');
  const unconfirmed = pools.filter((pool) => pool.reliability === 'unverified');
  const rough = pools.filter((pool) => pool.approximate);
  return [
    ...(vague.length === 0 ? [] : [{ tone: 'warning' as const, title: `What happens to ${counted(pgs, 'placement group')} is not known`, text: `${pgs === 1 ? 'It is' : 'They are'} of ${names(vague)} and ${pgs === 1 ? 'is' : 'are'} not clean now.` }]),
    ...(dated.length === 0 ? [] : [{ tone: 'warning' as const, title: datedTitle(dated), text: `${datedWhy(dated).replace(/^[a-z]/, (first) => first.toUpperCase())}.` }]),
    ...(gaps.others ? [{ tone: 'warning' as const, title: 'What happens to other OSDs on these disks is not known', text: 'The result covers only the OSDs that are known to be on them.' }] : []),
    ...(failed.length === 0 ? [] : [{ tone: 'warning' as const, title: `What happens to ${counted(failed.length, 'pool')} is not known`, text: `${counted(failed.length, 'pool')} could not be computed: ${names(failed)}.` }]),
    ...(gaps.aged ? [{ tone: 'info' as const, title: 'What happens now is not known: the data is old', text: 'This is what would have happened when the data was read.' }] : []),
    ...(against.length === 0 ? [] : [{ tone: 'info' as const, title: 'What happens is not certain: the prediction differs from the cluster', text: `The engine does not place every placement group of ${names(against)} as the cluster does.`, toldBelow: true }]),
    ...(unconfirmed.length === 0 ? [] : [{ tone: 'info' as const, title: 'What happens is not certain: the cluster does not confirm it', text: `The prediction for ${names(unconfirmed)} could not be compared with the cluster.`, toldBelow: true }]),
    ...(rough.length === 0 ? [] : [{ tone: 'info' as const, title: 'What happens is not certain: a part is an estimate', text: `The result for ${names(rough)} is approximate.` }]),
  ];
}

/** Whether a pool gets all its copies back once the lost OSDs are out. Without the use of the OSDs it is not known whether they have the room, so it is not told as good. */
export function recoversTold(pool: PoolLoss, approximate: boolean, missing: string | undefined): Told {
  const { recovery } = pool;
  if (recovery === undefined) return { label: 'Not computed', role: 'info' };
  const doubtful = approximate || pool.approximate || pool.uncertain > 0 || pool.verdict === 'uncertain';
  if (recovery.pgs_move === 0) return qualified({ label: 'Nothing to rebuild', role: 'healthy' }, pool.reliability, doubtful);
  return missing !== undefined || recovery.bytes_move === undefined ? { label: 'If there is room, not known', role: 'info' } : qualified({ label: 'Fully', role: 'healthy' }, pool.reliability, doubtful);
}
