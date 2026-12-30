import type { IconName } from '@omniviewdev/kit';

import { formatBytes } from '../../ceph';
import type { Measure, PoolImages, StoragePart, StorageState } from '../../data/useStorage';

/** What a part of the explorer is: the words and the cluster-file line that go with it. */
export type Subject = {
  /** "Block images", for a title. */
  readonly noun: string;
  /** The program the plugin runs for it. */
  readonly program: 'rbd' | 'radosgw-admin';
  /** The field of the cluster file's `run` section that names its cephx user. */
  readonly field: 'rbd_user' | 'rgw_user';
  /** A name for that user in the lines that are told. */
  readonly user: string;
  /** What "none" means for this part, in the words of a quiet line. */
  readonly none: { readonly title: string; readonly hint: string };
  /** What an empty list means when the part itself is well. */
  readonly empty: { readonly title: string; readonly hint: string };
};

export const IMAGES: Subject = {
  noun: 'Block images', program: 'rbd', field: 'rbd_user', user: 'omniview-rbd',
  none: { title: 'No pool stores block images', hint: 'No pool of this cluster has the application rbd.' },
  empty: { title: 'No block image exists', hint: 'The pools that were read hold no image.' },
};
export const BUCKETS: Subject = {
  noun: 'S3 buckets', program: 'radosgw-admin', field: 'rgw_user', user: 'omniview-rgw',
  none: { title: 'This cluster has no object gateway', hint: 'No gateway daemon is in the service map and no pool of the gateway exists.' },
  empty: { title: 'No bucket exists', hint: 'The object gateway has no bucket.' },
};
export const S3_USERS: Subject = {
  noun: 'S3 users', program: 'radosgw-admin', field: 'rgw_user', user: 'omniview-rgw',
  none: BUCKETS.none,
  empty: { title: 'No S3 user exists', hint: 'The object gateway has no user.' },
};

/** What a part says to a person. `lines` are for the cluster file, to be copied. */
export type Told = {
  readonly state: StorageState;
  readonly icon: IconName;
  readonly title: string;
  readonly hint: string;
  readonly tone: 'info' | 'warning' | 'error';
  readonly lines?: readonly string[];
};

const lower = (text: string): string => text.charAt(0).toLowerCase() + text.slice(1);
const joined = (...parts: ReadonlyArray<string | undefined>): string => parts.filter((part): part is string => part !== undefined && part !== '').join(' ');

/** The lines to add to the entry of the cluster for the user of a program. */
export const offLines = (subject: Subject): readonly string[] => ['run:', `  ${subject.field}: ${subject.user}`];

/**
 * The words for a part that is not whole. Each state has its own, so that a missing right is never told as a missing program, and neither as a cluster that has nothing: off (no user in the cluster file), denied (cephx refused
 * the user), missing (the program is not there), unsupported, failed, none (the cluster has no such thing), reading (nothing came yet), and partial (some of it is left out, and the reason says which). `ok` has no words.
 */
export function told(part: StoragePart, subject: Subject): Told | undefined {
  const { state, reason } = part;
  switch (state) {
    case 'ok':
      return undefined;
    case 'off':
      return {
        state, icon: 'power', tone: 'info', lines: offLines(subject), title: `${subject.noun} are off`,
        hint: `The cluster file names no cephx user for ${subject.program}, so nothing is read. Add these lines to the entry of this cluster, with a user of its own whose rights the README shows, and connect again.${subject.program === 'radosgw-admin' ? " The plugin runs only read commands, but Ceph's own tool needs write permission on one object to start: somebody who has this key can damage the gateway's change log, which multisite sync relies on." : ' Its rights are read-only.'}`,
      };
    case 'denied':
      return { state, icon: 'shield-off', tone: 'error', title: `Ceph refused the user of ${subject.program}`, hint: joined(reason, `The cephx user ${subject.field} names needs the read-only rights that the README lists.`) };
    case 'missing':
      return { state, icon: 'puzzle', tone: 'error', title: `${subject.program} is not installed where the commands run`, hint: joined(reason, `Install ${subject.program} on the node, or use a toolbox image that has it.`) };
    case 'unsupported':
      return { state, icon: 'ban', tone: 'warning', title: `This Ceph release cannot give ${lower(subject.noun)}`, hint: joined(reason, `The command of ${subject.program} that reads them is not known to it.`) };
    case 'failed':
      return { state, icon: 'octagon-x', tone: 'error', title: `${subject.noun} could not be read`, hint: reason === '' ? 'No reason was given.' : reason };
    case 'none':
      return { state, icon: 'circle-help', tone: 'info', title: subject.none.title, hint: joined(subject.none.hint, reason) };
    case 'reading':
    case 'not-read':
      return { state, icon: 'loader', tone: 'info', title: `Reading ${lower(subject.noun)}`, hint: joined(state === 'reading' ? 'The first read is on its way.' : 'Nothing was read yet.', 'What is shown now is not complete. This page updates by itself.') };
    case 'partial':
      return { state, icon: 'triangle-alert', tone: 'warning', title: `${subject.noun} are listed in part`, hint: reason === '' ? 'Some of them could not be read.' : reason };
  }
}

/** A part with nothing to show for its page: no list, and the reason is the whole page. A part that is only partial, or only still reading, shows the rows it has. */
export const blocks = (part: StoragePart): boolean => part.state !== 'ok' && part.state !== 'partial' && part.state !== 'reading' && part.state !== 'not-read';

/** The pools whose images are left out of a list, each with its reason. */
export function leftOut(pools: readonly PoolImages[]): readonly { readonly pool: string; readonly why: Told }[] {
  return pools.flatMap((pool) => {
    const why = pool.part.state === 'ok' || pool.part.state === 'none' ? undefined : told(pool.part, IMAGES);
    return why === undefined ? [] : [{ pool: pool.pool, why }];
  });
}

/** A measured number as bytes, or the word for one that was not measured. */
export const measureText = (measure: Measure): string => (measure.state === 'measured' ? formatBytes(measure.bytes) : 'Not measured');

/** Why a number was not measured, in the words of the reader; absent for a measured one. */
export const measureWhy = (measure: Measure): string | undefined => (measure.state === 'measured' ? undefined : measure.why === '' ? 'The reader gave no reason.' : measure.why);

/** What one part of an opened image or bucket says when it is not whole, in one line; undefined when it is whole. The reason of the reader comes first. */
export function partLine(part: StoragePart): string | undefined {
  if (part.state === 'ok') return undefined;
  if (part.reason !== '') return part.reason;
  switch (part.state) {
    case 'denied':
      return 'Ceph refused the cephx user that reads it.';
    case 'missing':
      return 'The program that reads it is not where the commands run.';
    case 'unsupported':
      return 'This Ceph release does not offer the command that reads it.';
    case 'failed':
      return 'It could not be read.';
    default:
      return 'Not read yet. This page asks again.';
  }
}
