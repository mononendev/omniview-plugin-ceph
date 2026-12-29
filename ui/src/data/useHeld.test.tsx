// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import { HOLD_MS, useHeld } from './useHeld';

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

const start = (now: readonly string[], of = 'a') => renderHook((props: { now: readonly string[]; of: string }) => useHeld(props.now, props.of), { initialProps: { now, of } });
const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));

test('a mark comes at once and goes only after a calm time', () => {
  const { result, rerender } = start([]);
  expect(result.current).toEqual([]);
  rerender({ now: ['osdmap'], of: 'a' });
  expect(result.current).toEqual(['osdmap']);
  rerender({ now: [], of: 'a' });
  pass(HOLD_MS - 1);
  expect(result.current).toEqual(['osdmap']);
  pass(1);
  expect(result.current).toEqual([]);
});

test('a cluster that changes every ten seconds keeps one steady mark', () => {
  const { result, rerender } = start(['osdmap', 'pgs']);
  const seen = new Set<string>();
  for (let i = 0; i < 12; i += 1) {
    rerender({ now: i % 2 === 0 ? [] : ['osdmap'], of: 'a' });
    pass(10_000);
    seen.add(result.current.join());
  }
  expect([...seen]).toEqual(['osdmap,pgs']);
});

test('the marks of one question are not those of the next', () => {
  const { result, rerender } = start(['stale'], 'pool a');
  rerender({ now: [], of: 'pool b' });
  expect(result.current).toEqual([]);
});
