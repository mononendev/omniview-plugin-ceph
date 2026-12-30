// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import type { CephConnection } from './connection';
import type { Answer } from './useAnswer';
import { STORAGE_ACTIONS, useBucketPage } from './useStorage';

// Every question answers with buckets whose stats wait; each ask counts for the question it was asked for.
const asks = new Map<string, number>();
vi.mock('./useAnswer', () => ({
  useAnswer: (_connection: CephConnection, action: string, params: Readonly<Record<string, unknown>> | undefined): Answer<unknown> => {
    const question = `${action} ${JSON.stringify(params)}`;
    return {
      data: { pending: 5, total: 5, buckets: [], next_cursor: '', owners_unknown: 0 },
      state: 'ready',
      code: undefined,
      message: undefined,
      retry: () => asks.set(question, (asks.get(question) ?? 0) + 1),
    } as unknown as Answer<unknown>;
  },
}));

const connection = { connection: 'c1', status: 'ready' } as unknown as CephConnection;
const askedFor = (search: string): number => asks.get(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search })}`) ?? 0;

beforeEach(() => {
  vi.useFakeTimers();
  asks.clear();
});
afterEach(() => vi.useRealTimers());

test('a page that gave up on one question asks for the next, and "Read again" starts the asks over', () => {
  const { result, rerender } = renderHook(({ search }: { search: string }) => useBucketPage(connection, { search }), { initialProps: { search: 'a' } });
  act(() => vi.advanceTimersByTime(60_000));
  expect(result.current.stopped).toBe(true);
  const gaveUpAfter = askedFor('a');
  expect(gaveUpAfter).toBeGreaterThan(0);
  // A new question with the same count of waiting rows is asked again: the stop belonged to the other question.
  rerender({ search: 'b' });
  expect(result.current.stopped).toBe(false);
  act(() => vi.advanceTimersByTime(5_000));
  expect(askedFor('b')).toBe(1);
  act(() => vi.advanceTimersByTime(60_000));
  expect(result.current.stopped).toBe(true);
  // Read again: one ask at once, and the page asks by itself again.
  const before = askedFor('b');
  act(() => result.current.retry());
  expect(result.current.stopped).toBe(false);
  expect(askedFor('b')).toBe(before + 1);
  act(() => vi.advanceTimersByTime(5_000));
  expect(askedFor('b')).toBe(before + 2);
  expect(askedFor('a')).toBe(gaveUpAfter);
});
