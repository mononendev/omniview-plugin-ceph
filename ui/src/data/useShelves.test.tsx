// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import type { CephConnection } from './connection';
import { useShelves } from './useShelves';

const retry = vi.fn();
let data: unknown;
vi.mock('./useAnswer', () => ({ useAnswer: () => ({ data, state: 'ready', code: undefined, message: undefined, retry }) }));

const connection = { plugin: 'ceph', connection: 'lab' } as unknown as CephConnection;
const host = (over: object) => ({ name: 'ceph1', osds: [], shelves: [], drives: 0, behind: [], behind_unplaced: [], ...over });

beforeEach(() => {
  vi.useFakeTimers();
  retry.mockReset();
});
afterEach(() => vi.useRealTimers());

test('a failed start that the broker tries again by itself is asked for again at that time, and one that waits for a person is not', () => {
  const at = new Date(Date.now() + 15000).toISOString();
  data = { hosts: [host({ state: 'failed', retry_at: at })] };
  renderHook(() => useShelves(connection, {}));
  act(() => void vi.advanceTimersByTime(14000));
  expect(retry).not.toHaveBeenCalled();
  act(() => void vi.advanceTimersByTime(2000));
  expect(retry).toHaveBeenCalledTimes(1);

  retry.mockReset();
  data = { hosts: [host({ state: 'failed', needs_retry: true, retry_at: at })] };
  renderHook(() => useShelves(connection, {}));
  act(() => void vi.advanceTimersByTime(60000));
  expect(retry).not.toHaveBeenCalled();
});
