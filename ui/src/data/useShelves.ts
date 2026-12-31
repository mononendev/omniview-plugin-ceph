import { useEffect } from 'react';

import type { Shelves } from '../ceph';
import { ACTIONS } from '../ids';
import type { CephConnection } from './connection';
import { useAnswer, type Answer } from './useAnswer';

/** How soon an answer is asked for again while hosts are still being read, and while one uploads its broker and the page shows how far it is. */
const AGAIN = 5000;
const AGAIN_UPLOADING = 2000;
/** A little after the time that the broker names, so that the start is allowed when the question arrives. */
const RETRY_SLACK = 500;

/** Where the disks are. An answer comes at once with the hosts that are read by then; while one is still being read the same question is asked again, until every host is read or has failed. */
export function useShelves(connection: CephConnection, params: Readonly<Record<string, unknown>> | undefined): Answer<Shelves> {
  const answer = useAnswer<Shelves>(connection, ACTIONS.shelves, params);
  const reading = answer.data?.hosts.some((host) => host.state === 'reading') === true;
  const uploading = answer.data?.hosts.some((host) => host.state === 'reading' && host.upload !== undefined) === true;
  const { retry } = answer;
  useEffect(() => {
    if (!reading) return undefined;
    const timer = setInterval(retry, uploading ? AGAIN_UPLOADING : AGAIN);
    return () => clearInterval(timer);
  }, [reading, uploading, retry]);
  // A failed start that the broker tries again by itself at a time (`retry_at`) is asked for again then: nothing else would.
  const dueAt = answer.data?.hosts.reduce<number | undefined>((soonest, host) => {
    const at = host.state !== 'read' && host.needs_retry !== true && host.retry_at !== undefined ? Date.parse(host.retry_at) : Number.NaN;
    return Number.isFinite(at) && (soonest === undefined || at < soonest) ? at : soonest;
  }, undefined);
  useEffect(() => {
    if (dueAt === undefined) return undefined;
    const timer = setTimeout(retry, Math.max(dueAt - Date.now(), 0) + RETRY_SLACK);
    return () => clearTimeout(timer);
  }, [dueAt, retry]);
  return answer;
}
