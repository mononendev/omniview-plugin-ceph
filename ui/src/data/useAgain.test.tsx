// @vitest-environment jsdom
import { renderHook } from '@testing-library/react';
import { expect, test, vi } from 'vitest';

import { useAgain } from './useAgain';

test('a read that failed before its part was there is asked again once the part is', () => {
  const again = vi.fn();
  const { rerender } = renderHook(({ failed, read }: { failed: boolean; read: string | undefined }) => useAgain(failed, read, again), { initialProps: { failed: true, read: undefined as string | undefined } });
  expect(again).not.toHaveBeenCalled();
  rerender({ failed: true, read: 'a' });
  expect(again).toHaveBeenCalledTimes(1);
  // It fails again: it is not asked in a loop, only for a later state of the cluster.
  rerender({ failed: false, read: 'a' });
  rerender({ failed: true, read: 'a' });
  expect(again).toHaveBeenCalledTimes(1);
  rerender({ failed: true, read: 'b' });
  expect(again).toHaveBeenCalledTimes(2);
  // The part went and came back within the same minute.
  rerender({ failed: true, read: undefined });
  rerender({ failed: true, read: 'b' });
  expect(again).toHaveBeenCalledTimes(3);
});
