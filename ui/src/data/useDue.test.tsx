// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import type { ClusterBody, PartBody } from '../ceph';
import { CHANGE_MS, LATE_MS, useDue, useLateParts, type Wait } from './useDue';

const NOW = Date.parse('2026-12-27T12:00:00Z');
const ago = (ms: number): string => new Date(NOW - ms).toISOString();
const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));

beforeEach(() => void vi.useFakeTimers({ now: NOW }));
afterEach(() => void vi.useRealTimers());

const cluster = (...parts: readonly PartBody[]): ClusterBody => ({ fsid: 'f', release: { major: 19, name: 'squid', mixed: false }, connection: { state: 'ok' }, flags: [], counts: {}, parts });
const part = (name: string, cause: string, data_at: string): PartBody => ({ part: name, state: 'stale', cause, data_at, commands: [] });
const late = (...parts: readonly PartBody[]) => renderHook((props: { body: ClusterBody }) => useLateParts(props.body), { initialProps: { body: cluster(...parts) } });

test('data from before an interruption is late at once when it is old, and after two minutes when it is not', () => {
  const { result } = late(part('osdmap', 'interrupted', ago(3_600_000)), part('pgs', 'interrupted', ago(10_000)));
  pass(1);
  expect(result.current).toEqual(['osdmap']);
  // Nothing new comes from the backend: the time alone does it.
  pass(LATE_MS - 10_002);
  expect(result.current).toEqual(['osdmap']);
  pass(1);
  expect(result.current).toEqual(['osdmap', 'pgs']);
});

test('a normal change is quiet although the map was read minutes ago, and is late when the new one does not come', () => {
  const { result, rerender } = late(part('osdmap', 'changed', ago(290_000)));
  pass(CHANGE_MS - 1);
  expect(result.current).toEqual([]);
  // Another part changes too: that does not start the time anew.
  rerender({ body: cluster(part('osdmap', 'changed', ago(290_000)), part('pgs', 'changed', ago(1_000))) });
  pass(1);
  expect(result.current).toEqual(['osdmap']);
  // The map is read again, and the cluster changes at once.
  rerender({ body: cluster(part('osdmap', 'changed', ago(-CHANGE_MS))) });
  expect(result.current).toEqual([]);
});

test('something without a time is due after it was there for long, and starts anew after it was gone', () => {
  const waits: readonly Wait[] = [{ id: 'a', ms: LATE_MS }];
  const { result, rerender } = renderHook((props: { waits: readonly Wait[] }) => useDue(props.waits), { initialProps: { waits } });
  pass(LATE_MS - 1);
  rerender({ waits: [] });
  pass(1);
  rerender({ waits });
  pass(LATE_MS - 1);
  expect(result.current).toEqual([]);
  pass(1);
  expect(result.current).toEqual(['a']);
});
