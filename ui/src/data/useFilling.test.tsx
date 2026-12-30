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
// 'equal': an ask is answered with an equal answer (the runtime keeps data and generation); 'reject': the refresh rejects.
let mode: 'new' | 'equal' | 'reject' | 'moving' = 'new';
// The runtime opens another view for another binding, which has no data until the host answers it: a question without `again` is blank at first.
let blankPlain = false;
const blank = new Set<string>();
vi.mock('./useAnswer', async () => {
  const react = await import('react');
  return {
    useAnswer: (conn: CephConnection, action: string, params: Readonly<Record<string, unknown>> | undefined): Answer<unknown> => {
      const question = `${action} ${JSON.stringify(params)}`;
      questions.add(JSON.stringify(params));
      // Each ask that is answered brings a new answer with the same count of waiting rows.
      const [answers, setAnswers] = react.useState(0);
      const data = react.useMemo(() => ({ pending: mode === 'moving' ? 5 + answers : 5, total: 5, buckets: [], next_cursor: '', owners_unknown: 0, n: answers }), [answers]);
      const unready = conn.status !== 'ready';
      const empty = unready || blankPlain && params !== undefined && !('again' in params) && !blank.has(JSON.stringify(params));
      return {
        data: empty ? undefined : data,
        state: empty ? 'loading' : 'ready',
        code: undefined,
        message: undefined,
        generation: answers + 1,
        retry: () => {},
        ask: async () => {
          asks.set(question, (asks.get(question) ?? 0) + 1);
          if (mode === 'reject') throw new Error('not taken');
          if (answering && (mode === 'new' || mode === 'moving')) setAnswers((n) => n + 1);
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
  mode = 'new';
  blankPlain = false;
  blank.clear();
});
afterEach(() => vi.useRealTimers());

/** Lets time pass a second at a time, so that each answer is drawn before the next ask. */
const pass = (ms: number): void => {
  for (let t = 0; t < ms; t += 1000) act(() => vi.advanceTimersByTime(1000));
};

test('a page that gave up on one question asks for the next, and "Read again" starts the asks over', () => {
  const { result, rerender } = renderHook(({ search }: { search: string }) => useBucketPage(connection, { search }), { initialProps: { search: 'a' } });
  pass(90_000);
  expect(result.current.stopped).toBe(true);
  const gaveUpAfter = askedFor('a');
  expect(gaveUpAfter).toBeGreaterThan(0);
  // A new question with the same count of waiting rows is asked again: the stop belonged to the other question.
  rerender({ search: 'b' });
  expect(result.current.stopped).toBe(false);
  pass(6_000);
  expect(askedFor('b')).toBe(1);
  pass(90_000);
  expect(result.current.stopped).toBe(true);
  // Read again: a new read with `again` counted up (the plugin then reads anew what is older than a few seconds), and the page asks by itself again.
  act(() => result.current.retry());
  expect(result.current.stopped).toBe(false);
  expect(asks.has(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search: 'b', again: 1 })}`) || questions.has(JSON.stringify({ search: 'b', again: 1 }))).toBe(true);
  // Its answer is in at once here: the question is the plain one again, and the asks that follow are the automatic ones.
  const before = askedFor('b');
  pass(6_000);
  expect(askedFor('b')).toBe(before + 1);
  expect(asks.get(`${STORAGE_ACTIONS.buckets} ${JSON.stringify({ search: 'b', again: 1 })}`)).toBeUndefined();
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


// The runtime keeps the data object and the generation for an equal answer (useBinding: "an equal delivery changes nothing"), so an answer that brings nothing
// is not seen at all. An ask that is still out after 90 s counts as an answer without progress: the page neither waits ten minutes nor asks over a running read.
test('an equal answer, which the runtime does not show, is no reason to wait for ever: the page asks again after 90 s and stops at the most asks', () => {
  mode = 'equal';
  const { result } = renderHook(() => useBucketPage(connection, { search: 'same' }));
  pass(80_000);
  expect(askedFor('same')).toBe(1);
  pass(20_000);
  expect(askedFor('same')).toBe(2);
  pass(800_000);
  expect(result.current.stopped).toBe(true);
  expect(askedFor('same')).toBeLessThan(12);
});

test('a refresh that the host could not take is no running ask: the next tick asks again, and the page gives up after a minute', async () => {
  mode = 'reject';
  const { result } = renderHook(() => useBucketPage(connection, { search: 'rejected' }));
  for (let t = 0; t < 120_000; t += 1000) await act(async () => vi.advanceTimersByTimeAsync(1000));
  expect(result.current.stopped).toBe(true);
  expect(askedFor('rejected')).toBe(14);
});

test('only the explicit "Read again" asks with `again`, and the automatic asks after its answer do not', () => {
  const { result } = renderHook(() => useBucketPage(connection, { search: 'x' }));
  act(() => result.current.retry());
  expect(questions.has(JSON.stringify({ search: 'x', again: 1 }))).toBe(true);
  pass(1_000);
  const before = [...questions];
  pass(20_000);
  expect(before.filter((q) => q.includes('again'))).toHaveLength(1);
  // After the answer to the explicit ask, the question is the plain one again.
  expect(askedFor('x')).toBeGreaterThan(0);
});

// Every answer carries answered_at, so each delivery differs and the runtime counts it. The lists may have used the commands of this minute (24 of 30), and then nothing moves until the next one: that is no stall.
test('a minute without progress is no stall, and longer than that stops the asking', () => {
  const { result } = renderHook(() => useBucketPage(connection, { search: 'stamp' }));
  pass(65_000);
  expect(result.current.stopped).toBe(false);
  expect(askedFor('stamp')).toBeGreaterThan(10);
  pass(25_000);
  expect(result.current.stopped).toBe(true);
});

test('the last answer of a question stays while the binding changes under it (`again` dropped)', () => {
  const { result } = renderHook(() => useBucketPage(connection, { search: 'keep' }));
  expect(result.current.data).toBeDefined();
  blankPlain = true;
  act(() => result.current.retry());
  pass(1_000);
  // The plain question has no data in its new view; the page still shows the answer it had, as ready.
  expect(result.current.data).toBeDefined();
  expect(result.current.state).toBe('ready');
});

// A connection that is not ready has no binding: the page must not show the last answer as a current one then.
test('the last answer is held only while the connection is ready', () => {
  const { result, rerender } = renderHook(({ c }: { c: CephConnection }) => useBucketPage(c, { search: 'hold' }), { initialProps: { c: connection } });
  expect(result.current.data).toBeDefined();
  rerender({ c: { ...connection, status: 'loading' } as CephConnection });
  expect(result.current.data).toBeUndefined();
  expect(result.current.state).toBe('loading');
});

// An answer that always moves is never a stall; the cap ends the asking, and it says ten minutes.
test('a page whose answers keep moving stops after ten minutes of asks', () => {
  mode = 'moving';
  renderHook(() => useBucketPage(connection, { search: 'moving' }));
  pass(700_000);
  expect(askedFor('moving')).toBeGreaterThanOrEqual(105);
  expect(askedFor('moving')).toBeLessThanOrEqual(110);
});
