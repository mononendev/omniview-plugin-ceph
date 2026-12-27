import { useEffect, useRef } from 'react';

/** Asks again for a read that failed while its part was not there yet: once when the part has data (`read`, see `readKey`), and once more for each later state of the cluster while it still fails. */
export function useAgain(failed: boolean, read: string | undefined, again: (() => unknown) | undefined): void {
  const asked = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (read === undefined) asked.current = undefined;
    if (!failed || read === undefined || again === undefined || asked.current === read) return;
    asked.current = read;
    again();
  }, [failed, read, again]);
}
