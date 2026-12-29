// @vitest-environment jsdom
import * as runtime from '@omniviewdev/runtime/ui/v2';
import { renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import { answerWords } from '../parts/Shared';
import { reasonOf, useReadFailure, type FailedRead } from './readFailure';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), useBinding: vi.fn() }));

const REASON = 'The broker of node ceph1 did not start.';
const read: FailedRead = { plugin: 'ceph', connection: 'lab', action: 'shelves', input: '{}', code: 'INTERNAL' };
const questions = () => new Set(vi.mocked(runtime.useBinding).mock.calls.flatMap(([binding]) => (binding === undefined ? [] : [JSON.stringify(binding)])));

beforeEach(() => {
  vi.useFakeTimers({ now: Date.parse('2026-12-29T12:00:00Z') });
  vi.mocked(runtime.useBinding).mockReset().mockImplementation(((binding: unknown) => ({ data: binding === undefined ? undefined : runtime.jsonToValue({ known: true, code: 'INTERNAL', title: '', message: REASON }) })) as never);
});
afterEach(() => void vi.useRealTimers());

test('a page that failed says why in the words of the plugin, not the sentence of the window', () => {
  const { result, rerender } = renderHook((props: { failed: boolean }) => useReadFailure(props.failed ? { ...read } : undefined), { initialProps: { failed: true } });
  expect(result.current).toBe(REASON);
  expect(answerWords({ code: 'INTERNAL', message: 'This data could not be read.', reason: result.current }, 'none')).toBe(REASON);
  // Drawing the page again asks nothing new.
  vi.advanceTimersByTime(1000);
  rerender({ failed: true });
  expect(questions().size).toBe(1);
  rerender({ failed: false });
  expect(result.current).toBeUndefined();
  // The next failure of the same read is another question.
  rerender({ failed: true });
  expect(questions().size).toBe(2);
});

test('without a reason the sentence of the window stays', () => {
  expect(reasonOf({ known: false, code: '', message: '' }, 'INTERNAL')).toBeUndefined();
  expect(reasonOf(undefined, 'INTERNAL')).toBeUndefined();
  // An earlier failure of the same read, of another kind.
  expect(reasonOf({ known: true, code: 'UNAVAILABLE', message: 'No quorum.' }, 'TIMEOUT')).toBeUndefined();
  expect(answerWords({ code: 'INTERNAL', message: 'This data could not be read.', reason: undefined }, 'none')).toBe('This data could not be read.');
  expect(answerWords({ code: 'NOT_FOUND', message: 'x', reason: 'No such pool.' }, 'This cluster does not have it.')).toBe('This cluster does not have it.');
});
