import { partName, timeWords, type AnswerData, type ClusterBody, type PartBody, type Unread } from '../ceph';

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

/** The oldest of the times at which parts that are old were read, or undefined when none is old. */
export function oldestOf(parts: ReadonlyArray<Pick<Unread, 'state' | 'data_at'>>): string | undefined {
  const times = parts.flatMap((part) => (part.state === 'stale' && part.data_at !== undefined ? [part.data_at] : []));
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
  if (status !== undefined && status.state !== 'ok' && status.state !== 'pending') {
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

/** The parts that are on their way: the first seconds of a connection. */
export const pendingParts = (cluster: ClusterBody): readonly PartBody[] => cluster.parts.filter(isWaiting);

export type Age = { readonly kind: 'old' | 'incomplete'; readonly label: string; readonly text: string };

/** What is wrong with the age of an answer that was computed from some parts of a cluster, or undefined when it is current. A part that is denied is not an age: the answer says that itself. */
export function ageOf(data: AnswerData | undefined, cluster: ClusterBody | undefined, parts: readonly string[]): Age | undefined {
  if (data === undefined || !data.stale) return undefined;
  const used = parts.flatMap((part) => partOf(cluster, part) ?? []);
  if (data.connection.state !== 'ok' || used.some((part) => part.state === 'stale')) {
    const at = timeWords(data.oldest_at);
    return { kind: 'old', label: 'Old result', text: `computed from data${at === undefined ? ' that was not read again' : ` that was read at ${at} or later`}. It can be wrong now.` };
  }
  const waiting = used.filter(isWaiting);
  return waiting.length === 0 ? undefined : { kind: 'incomplete', label: 'Not complete', text: `${waiting.map((part) => partName(part.part)).join(', ')} ${waiting.length === 1 ? 'is' : 'are'} not read yet.` };
}

/** The parts that the answers about placement are computed from. */
export const PLACEMENT_PARTS = ['osdmap', 'pgs', 'usage', 'pool_usage'] as const;
