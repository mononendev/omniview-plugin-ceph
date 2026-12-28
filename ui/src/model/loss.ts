import { counted, type LossMode, type LossReport, type PoolLoss, type Verdict } from '../ceph';
import { qualified, type Told } from './protection';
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
export function poolVerdict(pool: PoolLoss, mode: LossMode, stopped?: Stopped): Told {
  if (pool.error !== undefined) return { label: 'Not computed', role: 'info' };
  // Told before I/O that stops: it is the worse of the two.
  if (mode === 'permanent' && pool.verdict !== 'data_lost' && pool.uncertain_all_lost > 0) return { label: 'Data can be lost', role: 'error' };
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

/** The lost OSDs that are in and that Ceph does not mark out by itself: nothing of them is rebuilt until a person marks them out. */
export const leftIn = (report: LossReport): number => (report.recovery === undefined ? 0 : Math.max(0, report.recovery.mark_out.in - report.recovery.mark_out.automatic));

export type Headline = { readonly tone: 'success' | 'warning' | 'error' | 'info'; readonly title: string; readonly text: string };

/**
 * The result in one sentence and what it means. While a flag stops client I/O, the loss of data stays the headline, and everything else is told under what is true now: that nothing is served, with or without this failure.
 */
export function headline(report: LossReport, stopped?: Stopped): Headline {
  const told = lossHeadline(report);
  if (stopped === undefined) return told;
  if (told.tone === 'error') return { ...told, text: `${told.text} ${stopped.now} in every pool, with or without this failure.` };
  const rest = told.tone === 'success' || told.title.startsWith('I/O continues') ? `this failure stops the I/O of no pool that was computed.${told.text.replace(/^Every placement group[^.]*\./, '')}` : `${told.title.replace(/^[A-HJ-Z]/, (first) => first.toLowerCase())}. ${told.text}`;
  return { tone: 'warning', title: `${stopped.now}, with or without this failure`, text: `When the pause is ended: ${rest}` };
}

function lossHeadline(report: LossReport): Headline {
  if (report.pools.length === 0) return { tone: 'info', title: 'There is no pool to compute', text: 'The cluster has no pool, or its pools were not read, so nothing is said of a loss.' };
  const having = (verdict: Verdict): readonly PoolLoss[] => report.pools.filter((pool) => pool.verdict === verdict);
  const unknown = report.pools.filter((pool) => pool.error !== undefined);
  // Only then is there nothing that the result does not know.
  const sure = report.pools.every((pool) => pool.error === undefined && pool.uncertain === 0 && pool.verdict !== 'uncertain' && pool.reliability === 'verified' && !pool.approximate);
  const lost = having('data_lost');
  const stopped = having('io_stops');
  const vague = report.pools.filter((pool) => pool.error === undefined && (pool.uncertain > 0 || pool.verdict === 'uncertain'));
  const bare = report.pools.filter((pool) => pool.error === undefined && pool.uncertain_all_lost > 0);
  const naked = bare.reduce((sum, pool) => sum + pool.uncertain_all_lost, 0);
  const more = naked === 0 ? '' : ` ${counted(naked, 'more placement group')} that ${naked === 1 ? 'is' : 'are'} not clean now would keep no copy, or too few chunks.`;
  const worse = `${vague.length === 0 ? '' : ` It can be worse: ${names(vague)} ${vague.length === 1 ? 'has' : 'have'} placement groups that are uncertain.`}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`;
  const caveat = `${more}${worse}`;
  if (lost.length > 0) {
    const pgs = lost.reduce((sum, pool) => sum + pool.pgs_lose_data, 0);
    return { tone: 'error', title: `Data is lost in ${counted(lost.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(lost)} ${pgs === 1 ? 'keeps' : 'keep'} too few copies or chunks.${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until the data is rebuilt.`}${caveat}` };
  }
  if (naked > 0 && report.mode === 'permanent') {
    return {
      tone: 'error', title: `Data can be lost in ${counted(bare.length, 'pool')}`,
      text: `${counted(naked, 'placement group')} of ${names(bare)} would keep no copy, or too few chunks, and ${naked === 1 ? 'is' : 'are'} not clean now: nothing shows that the data is complete anywhere else.${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until enough copies are rebuilt.`}${worse}`,
    };
  }
  if (stopped.length > 0) {
    const pgs = stopped.reduce((sum, pool) => sum + pool.pgs_lose_availability, 0);
    const back = report.mode === 'outage' ? 'No data is lost: I/O goes on when the OSDs are back.' : `${sure ? 'No data is lost' : 'No loss of data was found'}: I/O goes on when enough copies are rebuilt${leftIn(report) > 0 ? ', which does not start by itself' : ''}.`;
    return { tone: 'warning', title: `I/O stops in ${counted(stopped.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(stopped)} ${pgs === 1 ? 'falls' : 'fall'} below min_size. ${back}${caveat}` };
  }
  if (unknown.length === report.pools.length && report.pools.length > 0) return { tone: 'info', title: 'No pool could be computed', text: caveat.trim() };
  if (naked > 0) {
    const others = vague.length > bare.length ? ` More placement groups are uncertain, in ${counted(vague.length, 'pool')}: ${names(vague)}.` : '';
    return {
      tone: 'warning', title: `${counted(naked, 'placement group')} can stop until the OSDs are back`,
      text: `They are of ${names(bare)} and are not clean now. I/O to them can stop until the OSDs are back: no copy, or too few chunks, would be left to read.${others}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`,
    };
  }
  const doubtful = report.pools.filter((pool) => pool.error === undefined && (pool.reliability !== 'verified' || pool.approximate || pool.verdict === 'uncertain'));
  const known = report.pools.filter((pool) => pool.error === undefined);
  if (known.every((pool) => pool.verdict === 'uncertain' && pool.uncertain === pool.pgs)) return { tone: 'warning', title: 'It is not known what happens', text: `No placement group is known to be clean, so nothing can be said of ${names(known)}.${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}` };
  if (doubtful.length > 0) return { tone: 'info', title: 'No harm was found, but this is not certain', text: `The cluster does not confirm the result, or some placement groups are uncertain, for ${counted(doubtful.length, 'pool')}: ${names(doubtful)}.${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}` };
  return { tone: unknown.length > 0 ? 'info' : 'success', title: 'I/O continues in every pool that was computed', text: `Every placement group that serves I/O now keeps at least min_size copies or chunks.${caveat}` };
}

/** Whether a pool gets all its copies back once the lost OSDs are out. Without the use of the OSDs it is not known whether they have the room, so it is not told as good. */
export function recoversTold(pool: PoolLoss, approximate: boolean, missing: string | undefined): Told {
  const { recovery } = pool;
  if (recovery === undefined) return { label: 'Not computed', role: 'info' };
  const doubtful = approximate || pool.approximate || pool.uncertain > 0;
  if (recovery.pgs_move === 0) return qualified({ label: 'Nothing to rebuild', role: 'healthy' }, pool.reliability, doubtful);
  return missing !== undefined || recovery.bytes_move === undefined ? { label: 'If there is room, not known', role: 'info' } : qualified({ label: 'Fully', role: 'healthy' }, pool.reliability, doubtful);
}
