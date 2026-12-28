import { counted, type AnswerData, type ClusterBody, type Pull } from '../ceph';
import { ageOf, isSettled } from './freshness';
import { namesOf, type Told } from './shelves';

/** What else changes the advice: `aged` when the data behind the verdict is old or could not be renewed, the flags of the cluster, and the state of the OSDs on the drive. */
export type PullFacts = { readonly aged: boolean; readonly flags: readonly string[]; readonly osds: ReadonlyArray<{ readonly id: number; readonly up: boolean; readonly in: boolean }> };

/** Whether a verdict rests on data that is old, or that could not be renewed. */
export const isAged = (answer: { readonly state: string; readonly data: { readonly data?: AnswerData } | undefined }, cluster: ClusterBody | undefined): boolean => answer.state === 'failed' || !isSettled(ageOf(answer.data?.data, cluster));

export type PullTold = {
  /** The person must leave the drive where it is. */
  readonly keep: boolean;
  readonly state: Told;
  /** The verdict, whole when it is read alone. */
  readonly title: string;
  readonly text: string;
};

const UNKNOWN: Told = { label: 'Not known', role: 'attention' };

/** Whether the verdict rests only on OSDs that are not known to be on the drive. */
const isAssumed = (pull: Pull | undefined): boolean => (pull?.assumed ?? []).length > 0;

/** Whether the drive must stay where it is, by what is known of the OSDs on it. */
export const mustStay = (pull: Pull | undefined): boolean => !isAssumed(pull) && (pull?.verdict === 'last_copy' || pull?.verdict === 'maybe_last');

/** A flag that keeps recovery from finishing, so that nobody waits for it in vain. */
function stopped(flags: readonly string[]): string {
  const stopping = ['norecover', 'nobackfill'].filter((flag) => flags.includes(flag));
  return stopping.length === 0 ? '' : ` ${stopping.length === 1 ? `The flag ${stopping[0]} is` : `The flags ${stopping.join(' and ')} are`} set, so recovery does not finish: waiting alone does not help.`;
}

/** Whether waiting helps: not while a flag stops recovery, and only later for an OSD that Ceph has not marked out. */
function waits({ flags, osds }: PullFacts): string {
  const flag = stopped(flags);
  const held = osds.filter((osd) => !osd.up && osd.in).map((osd) => osd.id);
  if (flag !== '' || held.length === 0) return flag;
  return flags.includes('noout')
    ? ` The flag noout is set, so Ceph does not mark ${namesOf(held)} out and does not rebuild the copies: waiting alone does not help.`
    : ` Ceph starts to rebuild the copies when it marks ${held.length > 2 ? 'them' : namesOf(held)} out.`;
}

/**
 * What a pull of the drive does to the data, in words for a person who stands in front of the shelf. Only `elsewhere` is good news, and only by data that is not old: what is not known is told as not known, never as safe.
 */
export function pullTold(pull: Pull | undefined, facts: PullFacts): PullTold {
  // The danger comes only from an OSD that may be somewhere else: said as not known. Were each disk told as one to keep, nobody would believe it at the one that matters.
  const assumed = isAssumed(pull);
  const reason = pull?.reason === undefined || pull.reason === '' ? '' : `${pull.reason.replace(/[.\s]+$/, '')}. `;
  const down = facts.osds.filter((osd) => !osd.up).map((osd) => osd.id);
  const up = facts.osds.filter((osd) => osd.up).map((osd) => osd.id);
  const pgs = pull?.pgs ?? 0;
  switch (assumed ? 'unknown' : pull?.verdict) {
    case 'last_copy':
      return {
        keep: true, state: { label: 'Do not pull', role: 'error' },
        title: `Do not pull: ${pgs === 0 ? 'some placement groups have' : `${counted(pgs, 'placement group')} ${pgs === 1 ? 'has' : 'have'}`} no other complete copy`,
        // A pool with one copy never gets another by waiting: the data must move off.
        text: `Without this disk that data can be lost for good. ${down.length > 0 ? `First get ${namesOf(down)} to run again, or save the data on the disk.` : `First take ${up.length === 0 ? 'its OSDs' : namesOf(up)} out of the cluster, keep ${up.length === 1 ? 'it' : 'them'} running, and wait until Ceph holds the data elsewhere.${stopped(facts.flags)}`}`,
      };
    case 'maybe_last':
      return { keep: true, state: { label: 'Do not pull', role: 'error' }, title: 'Do not pull: it may hold the only copy of some data', text: `${reason}Treat the disk as the last copy until this is settled.` };
    case 'missing':
      return {
        keep: false, state: { label: 'Wait', role: 'attention' }, title: 'Copies are missing: wait for recovery',
        text: `${reason === '' ? 'Its data is not fully rebuilt on other disks. ' : reason}${waits(facts).trimStart()}`.trimEnd(),
      };
    case 'in_use':
      if (facts.aged) break;
      return {
        keep: false, state: { label: 'In use', role: 'info' }, title: 'In use: a pull takes one copy of its data away',
        text: `No data is lost by that alone${pgs === 0 ? '' : `: ${pgs === 1 ? 'its placement group has' : `each of its ${counted(pgs, 'placement group')} has`} another complete copy`}. To be safe, take ${facts.osds.length > 1 ? 'its OSDs' : 'the OSD'} out of the cluster first and wait until Ceph holds the data elsewhere.`,
      };
    case 'elsewhere':
      if (facts.aged) break;
      return {
        keep: false, state: { label: 'Data is safe', role: 'healthy' }, title: 'Ceph holds all its data elsewhere',
        text: `${up.length === 0 ? 'No placement group needs this disk.' : `No placement group needs this disk, but ${namesOf(up)} still ${up.length === 1 ? 'runs' : 'run'} on it: stop ${up.length === 1 ? 'it' : 'them'} before you pull the disk.`}`,
      };
    default:
      break;
  }
  const old = facts.aged && (pull?.verdict === 'elsewhere' || pull?.verdict === 'in_use');
  return { keep: false, state: UNKNOWN, title: 'Not known if data would be lost', text: `${old ? 'The data about the placement groups is old. ' : reason}Do not pull the disk until it is known.` };
}

/** The words before Ceph's own command. Only a drive that no data needs is spoken of as one to pull. */
export const askWords = (told: PullTold): string => (told.state.role === 'healthy' ? 'Ask Ceph once more right before you pull the disk:' : 'To check this with Ceph:');

/** Ceph's own answer for all OSDs that stop with the drive, asked at once: two of them can hold the two last copies. */
export const askCeph = (osds: readonly number[]): readonly string[] => (osds.length === 0 ? [] : [`ceph osd safe-to-destroy ${osds.map((id) => `osd.${id}`).join(' ')}`]);
