// @vitest-environment jsdom
import * as runtime from '@omniviewdev/runtime/ui/v2';
import { renderHook } from '@testing-library/react';
import { beforeEach, expect, test, vi } from 'vitest';

import { IMAGE_TYPE } from '../kinds/storage';
import type { CephConnection } from './connection';
import { useListed } from './useListed';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), useBinding: vi.fn(() => ({ data: undefined, state: { phase: 'ready' }, refresh: async () => {} })) }));

const connection = (over: Partial<CephConnection>): CephConnection =>
  ({ plugin: 'ceph', connection: 'lab', status: 'ready', types: new Set([IMAGE_TYPE]), ...over }) as unknown as CephConnection;

beforeEach(() => vi.mocked(runtime.useBinding).mockClear());

// The host finds a record of a kind (its palette search, its graph) only in a kind it lists: the page of the explorer lists the store of its kind, which reads
// nothing of rbd or radosgw-admin, so that what a page read is found.
test('a page lists its kind to the host once the connection is ready and serves the kind', () => {
  renderHook(() => useListed(connection({}), IMAGE_TYPE));
  expect(vi.mocked(runtime.useBinding).mock.calls.at(-1)?.[0]).toEqual({ source: 'resources', plugin: 'ceph', connection: 'lab', type: IMAGE_TYPE });
});

test('nothing is listed before the connection is ready or when the cluster does not serve the kind', () => {
  for (const over of [{ status: 'loading' as const }, { status: 'failed' as const }, { types: new Set<string>() }, { types: undefined }, { connection: undefined }]) {
    renderHook(() => useListed(connection(over), IMAGE_TYPE));
    expect(vi.mocked(runtime.useBinding).mock.calls.at(-1)?.[0]).toBeUndefined();
  }
});
