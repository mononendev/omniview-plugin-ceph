import { useEffect } from 'react';

import type { Shelves } from '../ceph';
import { ACTIONS } from '../ids';
import type { CephConnection } from './connection';
import { useAnswer, type Answer } from './useAnswer';

/** How soon an answer is asked for again while hosts are still being read, and while one uploads its broker and the page shows how far it is. */
const AGAIN = 5000;
const AGAIN_UPLOADING = 2000;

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
  return answer;
}
