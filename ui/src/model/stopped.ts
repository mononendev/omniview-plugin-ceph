import { isUpdating, type ClusterBody } from '../ceph';
import { partOf } from './freshness';

/** What ends a pause. Ceph has one word for both flags. */
export const UNPAUSE = 'ceph osd unset pause';

/** Client I/O that a flag of the cluster stops: no pool serves it, whatever survives a failure. */
export type Stopped = {
  /** "I/O is stopped now", as a result says it. */
  readonly now: string;
  readonly title: string;
  readonly flags: string;
};

/** What the pause flags stop, from the flags of the cluster record and from what an answer says (`io_stopped`, which names them too). Either is enough: one of them can be some seconds behind. */
export function stoppedOf(flags: readonly string[] | undefined, said?: string): Stopped | undefined {
  const has = (flag: string): boolean => flags?.includes(flag) === true || said?.includes(flag) === true;
  const reads = has('pauserd');
  const writes = has('pausewr');
  if (reads && writes) return { now: 'I/O is stopped now', title: 'Client reads and writes are stopped', flags: 'The flags pauserd and pausewr are' };
  if (reads) return { now: 'Reads are stopped now', title: 'Client reads are stopped', flags: 'The flag pauserd is' };
  if (writes) return { now: 'Writes are stopped now', title: 'Client writes are stopped', flags: 'The flag pausewr is' };
  return said === undefined || said === '' ? undefined : { now: 'I/O is stopped now', title: 'Client I/O is stopped', flags: 'A flag of the cluster is' };
}

/** The sentence under the title. By old data it is not known whether the pause still holds. */
export function stoppedText(stopped: Stopped, cluster: ClusterBody | undefined): string {
  const map = partOf(cluster, 'osdmap');
  const old = map !== undefined && map.state !== 'ok' && !isUpdating(map);
  return `${stopped.flags} set${old ? ', by old data' : ''}: no pool serves ${stopped.now.startsWith('I/O') ? 'clients' : stopped.now.startsWith('Reads') ? 'reads' : 'writes'}, whatever survives a failure. An administrator ends it with this command:`;
}
