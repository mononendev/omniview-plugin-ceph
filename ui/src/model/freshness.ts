import { isUpdating, LATE_WORDS, partName, timeWords, type AnswerData, type ClusterBody, type PartBody, type PlacementCheck, type Reliability, type Unread } from '../ceph';

/** Why everything, or a part of everything, that the pages show is old. */
export type Trouble = {
  readonly kind: 'lost' | 'mismatch' | 'no_quorum' | 'no_answer' | 'no_manager' | 'late' | 'old';
  readonly tone: 'info' | 'warning' | 'error';
  readonly title: string;
  readonly text: string;
  /** The title in a few words, for a header and a list. */
  readonly short: string;
  readonly since: string | undefined;
  /** Only some parts are old: each record says it of itself. */
  readonly partly: boolean;
};

export const partOf = (cluster: ClusterBody | undefined, part: string): PartBody | undefined => cluster?.parts.find((candidate) => candidate.part === part);

/** The named parts from which nothing can be said now: refused, not offered, failed, not read yet or old. A good verdict that rests on one of them is not known. */
export const lackingOf = (cluster: ClusterBody | undefined, names: readonly string[]): readonly string[] =>
  names.filter((name) => {
    const part = partOf(cluster, name);
    return part === undefined || (part.state !== 'ok' && !isUpdating(part));
  });

/** "how full it is, whether it crashed": what is not known, as the end of a sentence. */
export const unknownWords = (unknown: readonly string[]): string => `Not known: ${unknown.join(', ')}.`;

/** Names the data that the cluster has of a part, to the minute, or undefined while it has none. */
export function readKey(cluster: ClusterBody | undefined, name: string): string | undefined {
  const part = partOf(cluster, name);
  return part !== undefined && (part.state === 'ok' || part.data_at !== undefined) ? (cluster?.data_as_of ?? 'read') : undefined;
}

/** The oldest of the times at which parts that are old were read, or undefined when none is old. */
export function oldestOf(parts: ReadonlyArray<Pick<Unread, 'state' | 'data_at' | 'cause' | 'late'>>): string | undefined {
  const times = parts.flatMap((part) => (part.state === 'stale' && !isUpdating(part) && part.data_at !== undefined ? [part.data_at] : []));
  return times.length === 0 ? undefined : times.reduce((a, b) => (Date.parse(b) < Date.parse(a) ? b : a));
}

const sinceWords = (since: string | undefined): string => {
  const at = timeWords(since);
  return at === undefined ? '' : ` since ${at}`;
};

/** Another cluster answers: the backend serves nothing of the old one any more. */
export const MISMATCH: Trouble = {
  kind: 'mismatch', tone: 'error', title: 'Another cluster answers', short: 'Another cluster answers', since: undefined, partly: false,
  text: 'This connection now reaches a cluster with another fsid, so nothing is shown. Check the hosts (or the Kubernetes context of a Rook cluster) and the fsid of the connection.',
};

/** Parts whose new data does not come although the cluster answers: which, from when, and why. */
function lateTrouble(cluster: ClusterBody): Trouble | undefined {
  const late = cluster.parts.filter((part) => part.late === true && part.state === 'stale');
  if (late.length === 0) return undefined;
  const names = late.slice(0, 4).map((part) => partName(part.part)).join(', ');
  const causes = [...new Set(late.map((part) => part.cause ?? ''))].flatMap((cause) => (LATE_WORDS[cause] === undefined ? [] : [`${LATE_WORDS[cause]}.`]));
  return {
    kind: 'late', tone: 'warning', title: late.some((part) => part.cause === 'interrupted') ? 'Not read again after an interruption' : 'Newer data is not read yet', short: 'Old data', since: undefined, partly: true,
    text: `${causes.join(' ')} From ${timeWords(oldestOf(late)) ?? 'an unknown time'} or later: ${names}${late.length > 4 ? ` and ${late.length - 4} more` : ''}.`,
  };
}

/** Why the data of a cluster is old, or undefined while the cluster answers and its data is renewed. */
export function troubleOf(cluster: ClusterBody): Trouble | undefined {
  const { state, since } = cluster.connection;
  const status = partOf(cluster, 'status');
  const read = timeWords(status?.data_at);
  const from = read === undefined ? 'What is shown is old.' : `What is shown is from ${read} or before.`;
  // Where ceph runs: the hosts over SSH, or the toolbox pod of a Rook cluster.
  const where = cluster.transport?.via === 'kubernetes' ? 'the toolbox pod' : 'the hosts';
  switch (state) {
    case 'mismatch':
      return { ...MISMATCH, since };
    case 'lost':
      return { kind: 'lost', tone: 'warning', title: 'The connection is lost', short: 'Connection lost', since, partly: false, text: `No answer from ${where} of this cluster${sinceWords(since)}. ${from}` };
    case 'no_quorum':
      return { kind: 'no_quorum', tone: 'error', title: 'The monitors do not answer', short: 'Monitors do not answer', since, partly: false, text: `Ceph says so itself${sinceWords(since)}: they have no quorum, or ${where} cannot reach them. Without a quorum clients stop too: more than half of the monitors must run. ${from}` };
    case 'no_answer':
      if (cluster.connection.busy === true) {
        return { kind: 'no_answer', tone: 'info', title: 'The link is busy', short: 'Link busy', since, partly: false, text: `The broker is being uploaded to a host of this cluster and fills the link, so ${where} answer late${sinceWords(since)}. The connection is not lost: bytes arrive. ${from} This page updates by itself.` };
      }
      return { kind: 'no_answer', tone: 'warning', title: 'The cluster does not answer in time', short: 'No answer in time', since, partly: false, text: `${where === 'the hosts' ? 'The hosts are' : 'The toolbox pod is'} reached, but the status of the cluster has not come within its time limit${sinceWords(since)}. Nothing shows why: the monitors may have no quorum, which stops clients too, or the link to ${where} is too slow. ${from}` };
    default:
  }
  if (status !== undefined && status.state !== 'ok' && status.state !== 'pending' && !isUpdating(status)) {
    return { kind: 'old', tone: 'warning', title: 'The cluster does not answer', short: 'Old data', since: undefined, partly: false, text: `The status could not be read again. ${from}` };
  }
  if (cluster.manager?.state === 'none') {
    const at = timeWords(oldestOf(cluster.parts));
    return {
      kind: 'no_manager', tone: 'warning', title: 'No manager is active', short: 'No active manager', since: cluster.manager.since, partly: true,
      text: `The monitors answer: the health checks and the maps are current. A manager reports the states of the placement groups, the use and the I/O, and none has run${sinceWords(cluster.manager.since)}.${at === undefined ? '' : ` That data is from ${at} or later.`}`,
    };
  }
  return lateTrouble(cluster);
}

/** A part that is on its way: it was never asked for so far, and nothing prevents it. */
export const isWaiting = (part: Pick<PartBody, 'state' | 'cause'> | undefined): boolean => part?.state === 'pending' && (part.cause ?? '') === '';

/** Parts or notes of them, with the mark of those that wait too long. */
export const withLate = <T extends { readonly part: string }>(notes: readonly T[], names: readonly string[]): readonly T[] => (notes.some((note) => names.includes(note.part)) ? notes.map((note) => (names.includes(note.part) ? { ...note, late: true } : note)) : notes);

/** A cluster of which the named parts are told as being renewed although they are current: their mark is held (`useHeld`). The data is the new one. */
export const withHeld = (cluster: ClusterBody, names: readonly string[]): ClusterBody => {
  if (!cluster.parts.some((part) => part.state === 'ok' && names.includes(part.part))) return cluster;
  return { ...cluster, parts: cluster.parts.map((part) => (part.state === 'ok' && names.includes(part.part) ? { ...part, state: 'stale', cause: 'changed' } : part)) };
};

type Judged = { readonly data?: AnswerData; readonly reliability?: Reliability; readonly check?: PlacementCheck; readonly pools?: readonly object[] };

const unsure = <T extends object>(judged: T): T => ('reliability' in judged && judged.reliability === 'verified' ? { ...judged, reliability: 'unverified' } : judged);

/** An answer whose mark is held: the new numbers, not yet told as verified, so that the mark of a cluster that recovers does not come and go. */
export function withHeldDoubt<T>(answer: T): T {
  const judged = answer as Judged;
  if (judged.data === undefined || judged.data.stale) return answer;
  return {
    ...unsure(judged), data: { ...judged.data, stale: true }, ...(judged.check === undefined ? {} : { check: unsure(judged.check) }), ...(judged.pools === undefined ? {} : { pools: judged.pools.map(unsure) }),
  } as T;
}

/** The parts that are on their way: the first seconds of a connection. */
export const pendingParts = (cluster: ClusterBody): readonly PartBody[] => cluster.parts.filter(isWaiting);

export type Age = { readonly kind: 'old' | 'incomplete' | 'updating'; readonly label: string; readonly text: string };

/** What is wrong with the age of an answer that was computed from some parts of a cluster, or undefined when it is current. A part that is denied is not an age: the answer says that itself. */
export function ageOf(data: AnswerData | undefined, cluster: ClusterBody | undefined): Age | undefined {
  if (data === undefined || !data.stale) return undefined;
  const used = data.parts.flatMap((part) => partOf(cluster, part) ?? []);
  const at = timeWords(data.oldest_at);
  const from = `computed from data${at === undefined ? ' that was not read again' : ` that was read at ${at} or later`}`;
  if (data.connection.state !== 'ok' || used.some((part) => part.state === 'stale' && !isUpdating(part))) {
    const why = LATE_WORDS[used.find((part) => part.late === true)?.cause ?? ''];
    return { kind: 'old', label: 'Old result', text: `${from}. ${why === undefined ? '' : `${why}. `}It can be wrong now.` };
  }
  const waiting = used.filter(isWaiting);
  // The record of the cluster can be ahead of the answer: every part is current again, and the answer is computed anew in a moment.
  if (waiting.length === 0 && used.length > 0 && used.every((part) => part.state === 'ok' || isUpdating(part))) {
    if (data.late === true) return { kind: 'old', label: 'Old result', text: `${from}, and not again since. It can be wrong now.` };
    return { kind: 'updating', label: 'Updating', text: cluster?.restless === true ? `the cluster keeps changing. This is ${from}.` : 'newer data is on its way.' };
  }
  return waiting.length === 0 ? undefined : { kind: 'incomplete', label: 'Not complete', text: `${waiting.map((part) => partName(part.part)).join(', ')} ${waiting.length === 1 ? 'is' : 'are'} not read yet.` };
}

/** The data is good enough to say that nothing is wrong in it: it is current, or it is only being renewed. */
export const isSettled = (age: Age | undefined): boolean => age === undefined || age.kind === 'updating';
