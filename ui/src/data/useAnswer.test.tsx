// @vitest-environment jsdom
import * as runtime from '@omniviewdev/runtime/ui/v2';
import { renderHook } from '@testing-library/react';
import { beforeEach, expect, test, vi } from 'vitest';

import { storageFailureWords } from '../pages/storage/parts';
import type { CephConnection } from './connection';
import { useAnswer } from './useAnswer';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), useBinding: vi.fn() }));
vi.mock('./useRecords', () => ({ useRecords: () => ({ records: [] }) }));

const connection = { plugin: 'ceph', connection: 'lab', status: 'ready' } as unknown as CephConnection;
const KEPT = { known: true, code: 'FORBIDDEN', title: 'Not permitted', message: 'cephx refused the rbd user of this connection for pool "vms".' };

// The host tells some failures by the phase of the binding alone, without an error: a read whose object is gone, one
// that was refused, one whose owner cannot be reached. Measured in Omniview 0.37.0: a renamed image (NotFound) left
// the page with no code and no message.
function failedWith(phase: string, error?: { readonly code: string; readonly message: string }) {
  vi.mocked(runtime.useBinding).mockReset().mockImplementation(((binding: { readonly action?: string } | undefined) => {
    if (binding?.action === 'read-failure') return { data: runtime.jsonToValue(KEPT), state: { phase: 'ready' }, refresh: async () => {} };
    return { data: undefined, state: { phase, ...(error === undefined ? {} : { error }) }, refresh: async () => {} };
  }) as never);
}

beforeEach(() => vi.mocked(runtime.useBinding).mockReset());

test('a read the host says is not found is NOT_FOUND, and the page says the object is gone', () => {
  failedWith('not-found');
  const { result } = renderHook(() => useAnswer(connection, 'storage_image', { pool: 'vms', namespace: '', image: 'gone' }));
  expect(result.current.state).toBe('failed');
  expect(result.current.code).toBe('NOT_FOUND');
  expect(storageFailureWords(result.current, 'This image does not exist any more.')).toBe('This image does not exist any more.');
});

test('a refusal told by the phase alone keeps the reason of the plugin', () => {
  failedWith('denied');
  const { result } = renderHook(() => useAnswer(connection, 'storage_image', { pool: 'vms', namespace: '', image: 'a' }));
  expect(result.current.code).toBe('FORBIDDEN');
  expect(result.current.reason).toBe(KEPT.message);
});

test('an owner that cannot be reached is UNAVAILABLE, and an error the host gives wins over the phase', () => {
  failedWith('unavailable');
  expect(renderHook(() => useAnswer(connection, 'storage_images', {})).result.current.code).toBe('UNAVAILABLE');
  failedWith('failed', { code: 'TIMEOUT', message: 'This data could not be read.' });
  expect(renderHook(() => useAnswer(connection, 'storage_images', {})).result.current.code).toBe('TIMEOUT');
});

// The reason belongs to the failure that is told: a failure of another code that the plugin kept for the same read is not its reason.
test('a refusal told by the phase alone does not take the reason of a failure of another code', () => {
  vi.mocked(runtime.useBinding).mockReset().mockImplementation(((binding: { readonly action?: string } | undefined) => {
    if (binding?.action === 'read-failure') return { data: runtime.jsonToValue({ ...KEPT, code: 'UNSUPPORTED' }), state: { phase: 'ready' }, refresh: async () => {} };
    return { data: undefined, state: { phase: 'unavailable' }, refresh: async () => {} };
  }) as never);
  const { result } = renderHook(() => useAnswer(connection, 'storage_images', {}));
  expect(result.current.code).toBe('UNAVAILABLE');
  expect(result.current.reason).toBeUndefined();
});
