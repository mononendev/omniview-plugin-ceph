// @vitest-environment jsdom
import { renderHook } from '@testing-library/react';
import { expect, test, vi } from 'vitest';

import type { PartBody } from '../ceph';
import { useAgain } from './useAgain';

const part = (state: PartBody['state'], data_at?: string): PartBody => ({ part: 'osdmap', state, commands: [], ...(data_at === undefined ? {} : { data_at }) });

test('a read that failed before its part was there is asked again once the part is', () => {
  const again = vi.fn();
  const { rerender } = renderHook(({ failed, of }: { failed: boolean; of: PartBody | undefined }) => useAgain(failed, of, again), { initialProps: { failed: true, of: part('pending') as PartBody | undefined } });
  expect(again).not.toHaveBeenCalled();
  rerender({ failed: true, of: part('ok', 'a') });
  expect(again).toHaveBeenCalledTimes(1);
  // It fails again: it is not asked in a loop, only when the part is read anew.
  rerender({ failed: false, of: part('ok', 'a') });
  rerender({ failed: true, of: part('ok', 'a') });
  expect(again).toHaveBeenCalledTimes(1);
  rerender({ failed: true, of: part('ok', 'b') });
  expect(again).toHaveBeenCalledTimes(2);
});
