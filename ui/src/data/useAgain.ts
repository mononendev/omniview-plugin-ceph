import { useEffect, useRef } from 'react';

import type { PartBody } from '../ceph';

/** Asks again, once for each time a part was read, for a read that failed while the part was not there yet. */
export function useAgain(failed: boolean, part: PartBody | undefined, again: (() => unknown) | undefined): void {
  const asked = useRef<string | undefined>(undefined);
  const read = part?.state === 'ok' ? (part.data_at ?? 'read') : undefined;
  useEffect(() => {
    if (!failed || read === undefined || again === undefined || asked.current === read) return;
    asked.current = read;
    again();
  }, [failed, read, again]);
}
