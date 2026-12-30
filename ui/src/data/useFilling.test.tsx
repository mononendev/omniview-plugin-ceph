// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import type { CephConnection } from './connection';
import type { Answer } from './useAnswer';
import { STORAGE_ACTIONS, useBucketPage } from './useStorage';

// Every question answers with buckets whose stats wait; each ask counts for the question it was asked for.
const asks = new Map<string, number>();
const questions = new Set<string>();
let answering = true;
vi.mock('./useAnswer', async () => {
  const react = await import('react');
  return {
    useAnswer: (_connection: CephConnection, action: string, params: Readonly<Record<string, unknown>> | undefined): Answer<unknown> => {
      const question = `${action} ${JSON.stringify(params)}`;
      questions.add(JSON.stringify(params));
      // Each ask that is answered brings a new answer with the same count of waiting rows.
      const [answers, setAnswers] = react.useState(0);
      const data = react.useMemo(() => ({ pending: 5, total: 5, buckets: [], next_cursor: '', owners_unknown: 0, n: answers }), [answers]);
      return {
        data,
        state: 'ready',
        code: undefined,
        message: undefined,
        retry: () => {
          asks.set(question, (asks.get(question) ?? 0) + 1);
          if (answering) setAnswers((n) => n + 1);
        },
      } as unknown as Answer<unknown>;
    },
  };
});

const connection = { connection: 'c1', status: 'ready' } as unknown as CephConnection;
const askedFor = (search: string): number => asks.get(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search })}`) ?? 0;

beforeEach(() => {
  vi.useFakeTimers();
  asks.clear();
  questions.clear();
  answering = true;
});
afterEach(() => vi.useRealTimers());

/** Lets time pass a second at a time, so that each answer is drawn before the next ask. */
const pass = (ms: number): void => {
  for (let t = 0; t < ms; t += 1000) act(() => vi.advanceTimersByTime(1000));
};

test('a page that gave up on one question asks for the next, and "Read again" starts the asks over', () => {
  const { result, rerender } = renderHook(({ search }: { search: string }) => useBucketPage(connection, { search }), { initialProps: { search: 'a' } });
  pass(60_000);
  expect(result.current.stopped).toBe(true);
  const gaveUpAfter = askedFor('a');
  expect(gaveUpAfter).toBeGreaterThan(0);
  // A new question with the same count of waiting rows is asked again: the stop belonged to the other question.
  rerender({ search: 'b' });
  expect(result.current.stopped).toBe(false);
  pass(5_000);
  expect(askedFor('b')).toBe(1);
  pass(60_000);
  expect(result.current.stopped).toBe(true);
  // Read again: a new read with `again` counted up (the plugin then reads anew what is older than a few seconds), and the page asks by itself again.
  act(() => result.current.retry());
  expect(result.current.stopped).toBe(false);
  expect(asks.has(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search: 'b', again: 1 })}`) || questions.has(JSON.stringify({ search: 'b', again: 1 }))).toBe(true);
  pass(5_000);
  expect(asks.get(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search: 'b', again: 1 })}`)).toBe(1);
  expect(askedFor('a')).toBe(gaveUpAfter);
});

test('an ask whose answer has not come is no stall, and is not asked again over itself', () => {
  answering = false;
  const { result } = renderHook(() => useBucketPage(connection, { search: 'slow' }));
  pass(60_000);
  expect(result.current.stopped).toBe(false);
  // A read of storage can run for 20 s: asking again would stand in its place, and nothing would ever be read.
  expect(askedFor('slow')).toBe(1);
});

