import { counted, type LossMode, type LossReport, type PoolLoss, type Verdict } from '../ceph';
import { qualified, type Told } from './protection';

/** What is chosen to fail: buckets by name and OSDs by id. */
export type Chosen = { readonly buckets: ReadonlySet<string>; readonly osds: ReadonlySet<number> };

export const isLossMode = (text: string | undefined): text is LossMode => text === 'outage' || text === 'permanent';

/** What is chosen, from the address of the page. Text that names nothing is left out. */
export function chosenOf(params: Readonly<Record<string, string | undefined>>): Chosen {
  const list = (text: string | undefined): string[] => (text ?? '').split(',').filter((part) => part !== '');
  return { buckets: new Set(list(params.buckets)), osds: new Set(list(params.osds).filter((part) => /^\d+$/.test(part)).map(Number)) };
}

/** What one pool is told by, for the loss that is simulated. */
export function poolVerdict(pool: PoolLoss, mode: LossMode): Told {
  if (pool.error !== undefined) return { label: 'Not computed', role: 'info' };
  if (pool.verdict === 'uncertain' && pool.uncertain_all_lost > 0) return { label: mode === 'outage' ? 'I/O can stop' : 'Data can be lost', role: 'attention' };
  return pool.verdict === 'uncertain' ? { label: 'Not certain', role: 'info' } : qualified(verdictOf(pool, mode), pool.reliability, pool.approximate);
}

function verdictOf(pool: PoolLoss, mode: LossMode): Told {
  const stopped = pool.already_unavailable + pool.already_no_data > 0;
  switch (pool.verdict) {
    case 'data_lost':
      return { label: 'Data is lost', role: 'error' };
    case 'io_stops':
      return { label: mode === 'outage' ? 'I/O stops until they return' : 'I/O stops until rebuilt', role: 'attention' };
    default:
      return stopped ? { label: 'No change, I/O is stopped now', role: 'attention' } : { label: 'I/O continues', role: 'healthy' };
  }
}

const names = (pools: readonly PoolLoss[]): string => {
  const first = pools.slice(0, 3).map((pool) => pool.name).join(', ');
  return pools.length > 3 ? `${first} and ${pools.length - 3} more` : first;
};

/** The lost OSDs that are in and that Ceph does not mark out by itself: nothing of them is rebuilt until a person marks them out. */
export const leftIn = (report: LossReport): number => (report.recovery === undefined ? 0 : Math.max(0, report.recovery.mark_out.in - report.recovery.mark_out.automatic));

export type Headline = { readonly tone: 'success' | 'warning' | 'error' | 'info'; readonly title: string; readonly text: string };

/** The result in one sentence and what it means. */
export function headline(report: LossReport): Headline {
  const having = (verdict: Verdict): readonly PoolLoss[] => report.pools.filter((pool) => pool.verdict === verdict);
  const unknown = report.pools.filter((pool) => pool.error !== undefined);
  const lost = having('data_lost');
  const stopped = having('io_stops');
  const vague = report.pools.filter((pool) => pool.error === undefined && (pool.uncertain > 0 || pool.verdict === 'uncertain'));
  const bare = report.pools.filter((pool) => pool.error === undefined && pool.uncertain_all_lost > 0);
  const naked = bare.reduce((sum, pool) => sum + pool.uncertain_all_lost, 0);
  const more = naked === 0 ? '' : ` ${counted(naked, 'more placement group')} that ${naked === 1 ? 'is' : 'are'} not known to be complete ${naked === 1 ? 'loses' : 'lose'} every OSD that serves ${naked === 1 ? 'it' : 'them'}.`;
  const caveat = `${more}${vague.length === 0 ? '' : ` It can be worse: ${names(vague)} ${vague.length === 1 ? 'has' : 'have'} placement groups that are uncertain.`}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`;
  if (lost.length > 0) {
    const pgs = lost.reduce((sum, pool) => sum + pool.pgs_lose_data, 0);
    return { tone: 'error', title: `Data is lost in ${counted(lost.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(lost)} ${pgs === 1 ? 'keeps' : 'keep'} too few copies or chunks.${stopped.length === 0 ? '' : ` I/O also stops in ${names(stopped)} until the data is rebuilt.`}${caveat}` };
  }
  if (stopped.length > 0) {
    const pgs = stopped.reduce((sum, pool) => sum + pool.pgs_lose_availability, 0);
    const back = report.mode === 'outage' ? 'No data is lost: I/O goes on when the OSDs are back.' : `${vague.length === 0 ? 'No data is lost' : 'No loss of data was found'}: I/O goes on when enough copies are rebuilt${leftIn(report) > 0 ? ', which does not start by itself' : ''}.`;
    return { tone: 'warning', title: `I/O stops in ${counted(stopped.length, 'pool')}`, text: `${counted(pgs, 'placement group')} of ${names(stopped)} ${pgs === 1 ? 'falls' : 'fall'} below min_size. ${back}${caveat}` };
  }
  if (unknown.length === report.pools.length && report.pools.length > 0) return { tone: 'info', title: 'No pool could be computed', text: caveat.trim() };
  if (naked > 0) {
    const effect = report.mode === 'outage' ? 'I/O to them can stop until the OSDs are back.' : 'If no complete copy is left on another OSD, their data is lost.';
    const others = vague.length > bare.length ? ` More placement groups are uncertain, in ${counted(vague.length, 'pool')}: ${names(vague)}.` : '';
    return {
      tone: 'warning', title: `${counted(naked, 'placement group')} ${naked === 1 ? 'loses' : 'lose'} every OSD that serves ${naked === 1 ? 'it' : 'them'}`,
      text: `They are of ${names(bare)} and are not known to be complete now. ${effect}${others}${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}`,
    };
  }
  const doubtful = report.pools.filter((pool) => pool.error === undefined && (pool.reliability !== 'verified' || pool.approximate || pool.verdict === 'uncertain'));
  const known = report.pools.filter((pool) => pool.error === undefined);
  if (known.every((pool) => pool.verdict === 'uncertain' && pool.uncertain === pool.pgs)) return { tone: 'warning', title: 'It is not known what happens', text: `No placement group is known to be clean, so nothing can be said of ${names(known)}.${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}` };
  if (doubtful.length > 0) return { tone: 'info', title: 'No harm was found, but this is not certain', text: `The cluster does not confirm the result, or some placement groups are uncertain, for ${counted(doubtful.length, 'pool')}: ${names(doubtful)}.${unknown.length === 0 ? '' : ` ${counted(unknown.length, 'pool')} could not be computed: ${names(unknown)}.`}` };
  return { tone: unknown.length > 0 ? 'info' : 'success', title: 'I/O continues in every pool that was computed', text: `Every placement group that serves I/O now keeps at least min_size copies or chunks.${caveat}` };
}
