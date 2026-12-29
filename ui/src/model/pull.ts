import { counted, isUpdating, type AnswerData, type CannotPlace, type ClusterBody, type Pull } from '../ceph';
import { ageOf, isSettled, isWaiting, partOf } from './freshness';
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
  /** A person may act on it, so it needs `ALONE` beside it. */
  readonly alone: boolean;
};

const UNKNOWN: Told = { label: 'Not known', role: 'attention' };

/** Whether the verdict rests only on OSDs that are not known to be on the drive. */
const isAssumed = (pull: Pull | undefined): boolean => (pull?.assumed ?? []).length > 0;

/** Whether data can be lost with the drive, by what is known of the OSDs on it. */
export const holdsLast = (pull: Pull | undefined): boolean => !isAssumed(pull) && (pull?.verdict === 'last_copy' || pull?.verdict === 'maybe_last');

/** Whether the drive must stay where it is now: data can be lost with it, or clients stop. */
export const mustStay = (pull: Pull | undefined): boolean => holdsLast(pull) || (!isAssumed(pull) && pull?.verdict === 'stops_io');

/** What a tile says of a drive that must stay. A pull that only stops clients has other words than one that loses data: in a cluster that recovers it is true of many disks. */
export const stayWords = (pull: Pull | undefined): string | undefined => (holdsLast(pull) ? 'Do not pull' : mustStay(pull) ? 'Not now' : undefined);

/** Each verdict is computed for one disk while all the others stay. */
export const ALONE = 'This is for this disk alone. After one disk is pulled, read again before the next.';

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

/** Copies that waiting does not give back: Ceph keeps a down OSD in, or the rule has no room without it. `all`: every group of the verdict is one. */
function unplaced({ pgs, down, stays_in: staysIn, room }: CannotPlace, all: boolean): string {
  const them = all ? '' : ' them';
  const of = all ? '' : ` of ${counted(pgs, 'placement group')}`;
  if (staysIn !== undefined) {
    const names = namesOf(down);
    // Marked out by hand, their data goes to the OSDs that are left, which can fill them: the reason why Ceph keeps them in. So no command here.
    const way =
      room === true
        ? `Bring ${names} back. If that is not possible, look in the failure simulator first: what the lost disks do to the OSDs that are left, before somebody marks an OSD out by hand.`
        : `Bring ${names} back, or add an OSD where the rule can use it.`;
    return ` Ceph does not mark ${names} out by itself: ${staysIn.replace(/[.\s]+$/, '')}. So it rebuilds nothing${of}: waiting does not help${them}. ${way}`;
  }
  return ` Ceph cannot place every copy${of} with the OSDs it has: waiting does not help${them}. ${down.length === 0 ? 'Add' : `Bring ${namesOf(down)} back, or add`} an OSD where the rule can use it.`;
}

/** Whether waiting brings the copies back: not for the groups that the rule cannot place, and not while a flag stops recovery, both said where both hold. */
function waitWords(facts: PullFacts, pgs: number, cannot: Pull['cannot_place']): string {
  if (cannot === undefined) return waits(facts);
  const all = cannot.pgs >= pgs;
  return `${unplaced(cannot, all)}${all ? stopped(facts.flags) : waits(facts)}`;
}

/** How the data gets off a disk whose OSDs run. An OSD that is out already is only waited for. `moving`: once all of them are out, data moves off the disk. */
function moveOff({ osds, flags }: PullFacts, moving = false): string {
  const up = osds.filter((osd) => osd.up);
  const inside = up.filter((osd) => osd.in).map((osd) => osd.id);
  const names = namesOf(up.map((osd) => osd.id));
  const many = up.length !== 1;
  // Each of the three holds a backfill, norecover too (measured on the sandbox cluster).
  const still = ['norecover', 'nobackfill', 'norebalance'].filter((flag) => flags.includes(flag));
  if (up.length > 0 && inside.length === 0 && moving && still.length > 0) {
    const one = still.length === 1;
    return `${names} ${many ? 'are' : 'is'} out, but Ceph does not move the data off this disk while the ${one ? 'flag' : 'flags'} ${still.join(', ').replace(/, ([^,]*)$/, ' and $1')} ${one ? 'is' : 'are'} set. Unset ${one ? 'it' : 'them'} first, keep ${many ? 'the OSDs' : 'the OSD'} running, and wait until Ceph holds the data elsewhere.`;
  }
  // It holds back only data that is not missing a copy, so whether it does here is not known.
  const held = flags.includes('norebalance') ? ' The flag norebalance is set, which can keep the data from moving.' : '';
  const wait = `wait until Ceph holds the data elsewhere.${stopped(flags)}${held}`;
  if (up.length > 0 && inside.length === 0 && moving) return `${names} ${many ? 'are' : 'is'} out, and data is moving off this disk or waits for its turn: keep ${many ? 'them' : 'it'} running, and ${wait}`;
  if (up.length > 0 && inside.length === 0) return `${names} ${many ? 'are' : 'is'} out already: keep ${many ? 'them' : 'it'} running, and ${wait} If nothing moves, Ceph has found no place for it.`;
  return `Take ${up.length === 0 ? 'its OSDs' : namesOf(inside)} out of the cluster, keep ${inside.length < up.length ? names : many ? 'them' : 'it'} running, and ${wait}`;
}

/** Why verdicts are more careful than they need to be: Ceph's account of where the objects are was not read, though the placement groups were. */
export function carefulWords(cluster: ClusterBody | undefined): string | undefined {
  const details = partOf(cluster, 'pg_details');
  if (details === undefined || details.state === 'ok' || isWaiting(details) || isUpdating(details) || partOf(cluster, 'pgs')?.state !== 'ok') return undefined;
  const why = details.state === 'denied' ? 'The key of this connection may not run ceph pg ls, so' : 'The answer of ceph pg ls was not read, so';
  return `${why} it is not known where Ceph has the objects of placement groups that are not clean. Some disks are then told as “Do not pull” or “Not known” that could be pulled.`;
}

/** The placement groups that stand still besides those that can be lost. */
const alsoStops = (pull: Pull | undefined): string => ((pull?.stops_io ?? 0) === 0 ? '' : ` ${counted(pull?.stops_io ?? 0, 'placement group')} ${pull?.stops_io === 1 ? 'stops' : 'stop'} I/O too.`);

/** An age in words that are short enough to read: the maps of a quiet cluster are read only every few minutes. */
const agoWords = (seconds: number): string => (seconds < 1 ? 'less than a second' : seconds < 120 ? counted(seconds, 'second') : counted(Math.floor(seconds / 60), 'minute'));

/** The verdicts that the backend gives only from data that are current, or settled (`changed_since_read`). `stops_io` and `maybe_last` can come from older data. */
const FROM_CURRENT: readonly (Pull['verdict'] | undefined)[] = ['missing', 'in_use', 'elsewhere'];

/** From when the data behind a verdict are, and that the backend still stands by it where the cluster changed since. It counts back from the verdict, not from now: the page can show it for a while. */
function readWords(pull: Pull | undefined): string {
  if (pull?.read_ago_s === undefined) return '';
  const read = ` Ceph's data were read ${agoWords(pull.read_ago_s)} before this verdict`;
  return pull.changed_since_read === true ? `${read}, pool settings included. Ceph reports changes since, but none that takes an OSD down or out or stops a placement group.` : `${read}${FROM_CURRENT.includes(pull.verdict) ? ', and Ceph has reported no change since' : ''}.`;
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
  // The verdict already counts the OSDs that may be there as if they were.
  const others = pull?.partial === true ? ' Other OSDs may be on this disk too; those that Ceph knows and nobody can place are counted as if they were.' : '';
  const read = readWords(pull);
  // Where Ceph reports changes, the reason ends with the age already.
  const dated = reason !== '' && pull?.changed_since_read === true ? '' : read;
  switch (assumed ? 'unknown' : pull?.verdict) {
    case 'last_copy':
      return {
        keep: true, alone: false, state: { label: 'Do not pull', role: 'error' },
        title: `Do not pull: ${pgs === 0 ? 'some placement groups have' : `${counted(pgs, 'placement group')} ${pgs === 1 ? 'has' : 'have'}`} no other complete copy`,
        // A pool with one copy never gets another by waiting: the data must move off.
        text: `Without this disk that data can be lost for good.${alsoStops(pull)} ${down.length > 0 ? `First get ${namesOf(down)} to run again, or save the data on the disk.` : moveOff(facts)}${read}`,
      };
    case 'maybe_last':
      return { keep: true, alone: false, state: { label: 'Do not pull', role: 'error' }, title: 'Do not pull: it may hold the only copy of some data', text: `${reason}Treat the disk as the last copy until this is settled.${dated}` };
    case 'stops_io':
      return {
        keep: true, alone: false, state: { label: 'Not now', role: 'error' },
        title: `Do not pull now: ${pgs === 0 ? 'some placement groups stop' : `${counted(pgs, 'placement group')} ${pgs === 1 ? 'stops' : 'stop'}`} I/O until recovery ends`,
        // Waiting is no way out for a pool that needs all its copies: the data must move off.
        text: `Too few copies would be left, so clients that use this data stand still. ${moveOff(facts)}${stopped(facts.flags) === '' && facts.flags.includes('noout') ? ' The flag noout is set: after a pull, recovery does not start by itself.' : ''}${read}`,
      };
    case 'missing': {
      const cannot = pull?.cannot_place;
      const title = cannot === undefined ? 'Copies are missing: wait for recovery' : cannot.pgs >= pgs ? 'Copies are missing: waiting does not bring them back' : 'Copies are missing: waiting brings back only some of them';
      return {
        keep: false, alone: true, state: { label: 'Wait', role: 'attention' }, title,
        text: `${reason === '' ? 'Its data is not fully rebuilt on other disks. ' : reason}${waitWords(facts, pgs, cannot).trimStart()}`.trimEnd() + dated,
      };
    }
    // With every OSD out, the backend gives this verdict only while data moves off or waits for its turn, or while norecover, nobackfill or norebalance holds it; else it is `missing`.
    case 'in_use':
      if (facts.aged) break;
      return {
        keep: false, alone: true, state: { label: 'In use', role: 'info' }, title: 'In use: a pull takes one copy of its data away',
        text: `No data is lost by that alone${pgs === 0 ? '' : `: ${pgs === 1 ? 'its placement group has' : `each of its ${counted(pgs, 'placement group')} has`} another complete copy`}. ${facts.osds.some((osd) => osd.up && osd.in) ? 'To be safe, empty it first. ' : ''}${moveOff(facts, true)}${others}${read}`,
      };
    case 'elsewhere':
      if (facts.aged) break;
      return {
        keep: false, alone: true, state: { label: 'Data is safe', role: pull?.partial === true ? 'info' : 'healthy' }, title: 'Ceph holds all its data elsewhere',
        text: `${up.length === 0 ? 'No placement group needs this disk.' : `No placement group needs this disk, but ${namesOf(up)} still ${up.length === 1 ? 'runs' : 'run'} on it: stop ${up.length === 1 ? 'it' : 'them'} before you pull the disk.`}${others}${read}`,
      };
    default:
      break;
  }
  const old = facts.aged && (pull?.verdict === 'elsewhere' || pull?.verdict === 'in_use');
  return { keep: false, alone: false, state: UNKNOWN, title: 'Not known if data would be lost', text: `${old ? 'The data about the placement groups is old. ' : reason}Do not pull the disk until it is known.` };
}

/** The words before Ceph's own command. Only a drive that no data needs is spoken of as one to pull. */
export const askWords = (told: PullTold): string => (told.state.role === 'healthy' ? 'Ask Ceph once more right before you pull the disk:' : 'To check this with Ceph:');

/** Ceph's own answer for all OSDs that stop with the drive, asked at once: two of them can hold the two last copies. Whether clients stop is another question to Ceph than whether data is lost. */
export function askCeph(pull: Pull | undefined): readonly string[] {
  if (pull === undefined || pull.osds.length === 0) return [];
  const names = pull.osds.map((id) => `osd.${id}`).join(' ');
  return [...(pull.verdict === 'stops_io' ? [`ceph osd ok-to-stop ${names}`] : []), `ceph osd safe-to-destroy ${names}`];
}
