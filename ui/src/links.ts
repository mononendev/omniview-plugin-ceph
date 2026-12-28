import type { PageLinkTarget } from '@omniviewdev/kit';

import { CRUSH_PAGE, OSD_PAGE, POOL_PAGE, SHELVES_PAGE, SIMULATE_PAGE, SSH_PAGE } from './ids';
import type { LossMode } from './ceph';

// Where each thing of the cluster is shown: the one place a name, a reference and the palette all open.

export const osdLink = (id: number): PageLinkTarget => ({ page: OSD_PAGE, params: { id: `osd.${id}` } });
export const poolLink = (name: string): PageLinkTarget => ({ page: POOL_PAGE, params: { name } });

/** The CRUSH page, on a bucket or an OSD by its name, on what a pool or a rule uses, or on the place of a placement group. */
export const crushLink = (on: { readonly select?: string; readonly pool?: string; readonly rule?: string; readonly pg?: string }): PageLinkTarget => ({
  page: CRUSH_PAGE,
  params: Object.fromEntries(Object.entries(on).filter((entry): entry is [string, string] => entry[1] !== undefined)),
});

/** A placement group, by its place: a page of its own is there only for one with a problem. */
export const pgLink = (id: string): PageLinkTarget => crushLink({ pg: id });

/** The shelves of the cluster, with one slot shown. */
export const shelvesLink = (at?: { readonly shelf: string; readonly slot: string }): PageLinkTarget => ({ page: SHELVES_PAGE, ...(at === undefined ? {} : { params: { shelf: at.shelf, slot: at.slot } }) });

/** The simulator with something chosen already: buckets, OSDs, shelves by id, or hosts whose disks are lost. */
export const simulateLink = (lost: {
  readonly buckets?: readonly string[];
  readonly osds?: readonly number[];
  readonly shelves?: readonly string[];
  readonly behind?: readonly string[];
  /** Of `osds`, those whose disk may hold other OSDs too. */
  readonly partial?: readonly number[];
  readonly mode?: LossMode;
}): PageLinkTarget => ({
  page: SIMULATE_PAGE,
  params: {
    ...(lost.buckets === undefined || lost.buckets.length === 0 ? {} : { buckets: lost.buckets.join(',') }),
    ...(lost.osds === undefined || lost.osds.length === 0 ? {} : { osds: lost.osds.join(',') }),
    ...(lost.shelves === undefined || lost.shelves.length === 0 ? {} : { shelves: lost.shelves.join(',') }),
    ...(lost.behind === undefined || lost.behind.length === 0 ? {} : { behind: lost.behind.join(',') }),
    ...(lost.partial === undefined || lost.partial.length === 0 ? {} : { partial: lost.partial.join(',') }),
    ...(lost.mode === undefined ? {} : { mode: lost.mode }),
  },
});

/** The SSH access of a connection: a page of the plugin, so the connection is a parameter. */
export const sshLink = (connection: string): PageLinkTarget => ({ page: SSH_PAGE, params: { id: connection } });

/** Where a subject of a next action is shown: "osd.3", "host:ceph1", "pool:rbd", "pg:1.a". A subject with no page of its own has none. */
export function subjectLink(subject: string): { readonly label: string; readonly to: PageLinkTarget | undefined } {
  const osd = /^osd\.(\d+)$/.exec(subject);
  if (osd !== null) return { label: subject, to: osdLink(Number(osd[1])) };
  const at = subject.indexOf(':');
  const kind = at < 0 ? '' : subject.slice(0, at);
  const name = subject.slice(at + 1);
  switch (kind) {
    case 'host':
      return { label: `host ${name}`, to: crushLink({ select: name }) };
    case 'pool':
      return { label: `pool ${name}`, to: poolLink(name) };
    case 'pg':
      return { label: `PG ${name}`, to: pgLink(name) };
    case 'mon':
      return { label: `monitor ${name}`, to: undefined };
    default:
      return { label: subject, to: undefined };
  }
}
