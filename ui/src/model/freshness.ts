import { isUpdating, partName, timeWords, type AnswerData, type ClusterBody, type PartBody, type PlacementCheck, type Reliability, type Unread } from '../ceph';

/** Why everything, or a part of everything, that the pages show is old. */
export type Trouble = {
  readonly kind: 'lost' | 'mismatch' | 'no_quorum' | 'no_manager' | 'old';
  readonly tone: 'warning' | 'error';
  readonly title: string;
  readonly text: string;
  /** The title in a few words, for a header and a list. */
  readonly short: string;
  readonly since: string | undefined;
  /** Only what a manager reports is old. */
  readonly partly: boolean;
};

export const partOf = (cluster: ClusterBody | undefined, part: string): PartBody | undefined => cluster?.parts.find((candidate) => candidate.part === part);

/** Names the data that the cluster has of a part, to the minute, or undefined while it has none. */
export function readKey(cluster: ClusterBody | undefined, name: string): string | undefined {
  const part = partOf(cluster, name);
  return part !== undefined && (part.state === 'ok' || part.data_at !== undefined) ? (cluster?.data_as_of ?? 'read') : undefined;
}

/** The oldest of the times at which parts that are old were read, or undefined when none is old. */
export function oldestOf(parts: ReadonlyArray<Pick<Unread, 'state' | 'data_at' | 'cause'>>): string | undefined {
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
  text: 'The hosts of this connection now reach a cluster with another fsid, so nothing is shown. Check the hosts and the fsid of the connection.',
};

/** Why the data of a cluster is old, or undefined while the cluster answers. */
export function troubleOf(cluster: ClusterBody): Trouble | undefined {
  const { state, since } = cluster.connection;
  const status = partOf(cluster, 'status');
  const read = timeWords(status?.data_at);
  const from = read === undefined ? 'What is shown is old.' : `What is shown is from ${read} or before.`;
  switch (state) {
    case 'mismatch':
      return { ...MISMATCH, since };
    case 'lost':
      return { kind: 'lost', tone: 'warning', title: 'The connection is lost', short: 'Connection lost', since, partly: false, text: `The hosts of this cluster have not answered${sinceWords(since)}. ${from}` };
    case 'no_quorum':
      return { kind: 'no_quorum', tone: 'error', title: 'The monitors do not answer', short: 'Monitors do not answer', since, partly: false, text: `They have no quorum${sinceWords(since)}, or are too slow. Without a quorum clients stop too: more than half of the monitors must run. ${from}` };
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
  return undefined;
}

/** A part that is on its way: it was never asked for so far, and nothing prevents it. */
export const isWaiting = (part: Pick<PartBody, 'state' | 'cause'> | undefined): boolean => part?.state === 'pending' && (part.cause ?? '') === '';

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
export function ageOf(data: AnswerData | undefined, cluster: ClusterBody | undefined, parts: readonly string[]): Age | undefined {
  if (data === undefined || !data.stale) return undefined;
  const used = parts.flatMap((part) => partOf(cluster, part) ?? []);
  const at = timeWords(data.oldest_at);
  if (data.connection.state !== 'ok' || used.some((part) => part.state === 'stale' && !isUpdating(part))) {
    return { kind: 'old', label: 'Old result', text: `computed from data${at === undefined ? ' that was not read again' : ` that was read at ${at} or later`}. It can be wrong now.` };
  }
  const waiting = used.filter(isWaiting);
  // The record of the cluster can be ahead of the answer: every part is current again, and the answer is computed anew in a moment.
  if (waiting.length === 0 && used.length > 0 && used.every((part) => part.state === 'ok' || isUpdating(part))) {
    return { kind: 'updating', label: 'Updating', text: 'newer data is on its way.' };
  }
  return waiting.length === 0 ? undefined : { kind: 'incomplete', label: 'Not complete', text: `${waiting.map((part) => partName(part.part)).join(', ')} ${waiting.length === 1 ? 'is' : 'are'} not read yet.` };
}

/** The data is good enough to say that nothing is wrong in it: it is current, or it is only being renewed. */
export const isSettled = (age: Age | undefined): boolean => age === undefined || age.kind === 'updating';

/** The parts that the answers about placement are computed from. */
export const PLACEMENT_PARTS = ['osdmap', 'pgs', 'usage', 'pool_usage'] as const;
