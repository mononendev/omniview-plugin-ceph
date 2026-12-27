import { useEffect, useState } from 'react';

/**
 * How long a mark stays after its reason is gone. The status is read every 10 s and an answer is computed anew at most every 15 s: with less, the marks of a cluster that recovers would go and come with every change of its
 * OSD map.
 */
export const HOLD_MS = 20_000;

const NONE: readonly string[] = [];

/** The names that are marked now, with all that were since the last calm time of `HOLD_MS`. A mark comes at once and goes late. `of` is what the marks are about: those of something else are forgotten. */
export function useHeld(now: readonly string[], of: string): readonly string[] {
  const [held, setHeld] = useState<{ readonly of: string; readonly names: readonly string[] }>({ of, names: NONE });
  const before = held.of === of ? held.names : NONE;
  const added = now.filter((name) => !before.includes(name));
  const names = added.length === 0 ? before : [...before, ...added];
  if (held.of !== of || names !== before) setHeld({ of, names });
  const calm = now.length === 0 && names.length > 0;
  useEffect(() => {
    if (!calm) return undefined;
    const timer = setTimeout(() => setHeld({ of, names: NONE }), HOLD_MS);
    return () => clearTimeout(timer);
  }, [calm, of]);
  return names;
}
