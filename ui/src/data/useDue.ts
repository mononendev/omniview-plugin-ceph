import { useEffect, useMemo, useRef, useState } from 'react';

import { isUpdating, type ClusterBody } from '../ceph';

/** How long "Updating" is a good word for data that is not the newest. After that a page says plainly from when the data is, and why. */
export const LATE_MS = 120_000;

/**
 * How long a part that the cluster has changed may take to be read again before the age of its data counts. The backend reads the maps of a quiet cluster only every few minutes, so at a change their data is often older than
 * `LATE_MS`, although it was right until seconds before.
 */
export const CHANGE_MS = 30_000;

/** Something that is due `LATE_MS` after the time `from`, and not before it was there for `ms`. */
export type Wait = { readonly id: string; readonly from?: string; readonly ms: number };

const NONE: readonly string[] = [];

/** The ids of what is due. The page draws again when the next one is, also when the backend says nothing any more. */
export function useDue(waits: readonly Wait[]): readonly string[] {
  const key = JSON.stringify(waits);
  const seen = useRef(new Map<string, number>());
  const [due, setDue] = useState(NONE);
  useEffect(() => {
    const list = JSON.parse(key) as readonly Wait[];
    const start = Date.now();
    const known = new Map(list.map((wait) => [wait.id, seen.current.get(wait.id) ?? start]));
    seen.current = known;
    const times = list.map((wait) => ({ id: wait.id, at: Math.max(known.get(wait.id)! + wait.ms, wait.from === undefined ? 0 : Date.parse(wait.from) + LATE_MS) }));
    let timer: ReturnType<typeof setTimeout> | undefined;
    const check = () => {
      const now = Date.now();
      setDue(times.flatMap(({ id, at }) => (at <= now ? [id] : [])));
      const next = Math.min(...times.flatMap(({ at }) => (at > now ? [at] : [])));
      if (Number.isFinite(next)) timer = setTimeout(check, next - now);
    };
    timer = setTimeout(check, 0);
    return () => clearTimeout(timer);
  }, [key]);
  // What is due can be gone since the last look.
  return useMemo(() => {
    const now = new Set((JSON.parse(key) as readonly Wait[]).map((wait) => wait.id));
    const left = due.filter((id) => now.has(id));
    return left.length === 0 ? NONE : left;
  }, [key, due]);
}

/** The parts of a cluster whose data is only being renewed by its cause, but for too long. */
export function useLateParts(cluster: ClusterBody | undefined): readonly string[] {
  const waits = (cluster?.parts ?? []).flatMap((part) => (isUpdating(part) && part.data_at !== undefined ? [{ id: `${part.part} ${part.data_at}`, from: part.data_at, ms: part.cause === 'changed' ? CHANGE_MS : 0 }] : []));
  const due = useDue(waits);
  return useMemo(() => (due.length === 0 ? NONE : due.map((id) => id.slice(0, id.indexOf(' ')))), [due]);
}
