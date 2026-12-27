import { expect, test } from 'vitest';

import { clusterOf, formatBytes, partWords, rateWords, unreadParts, type ClusterBody } from './ceph';

const cluster: ClusterBody = {
  fsid: '6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11',
  release: { major: 19, name: 'squid', mixed: false },
  connection: { state: 'ok' },
  flags: [],
  counts: {},
  parts: [
    { part: 'status', state: 'ok', commands: ['status'] },
    { part: 'pgs', state: 'denied', commands: ['pg dump pgs_brief'] },
    { part: 'usage', state: 'stale', data_at: '2026-12-27T10:00:00Z', commands: ['osd df tree'] },
  ],
};

test('a body is a cluster only when it has the members of one', () => {
  expect(clusterOf(cluster)).toBe(cluster);
  expect(clusterOf({ fsid: 'x' })).toBeUndefined();
  expect(clusterOf(null)).toBeUndefined();
  expect(clusterOf([cluster])).toBeUndefined();
});

test('sizes are binary and a value that was not reported is not zero', () => {
  expect(formatBytes(0)).toBe('0 B');
  expect(formatBytes(1536)).toBe('1.50 KiB');
  expect(formatBytes(3 * 1024 ** 4)).toBe('3.00 TiB');
  expect(rateWords(undefined, 'bytes')).toBe('Not reported');
  expect(rateWords(0, 'ops')).toBe('0 ops/s');
});

test('the parts that are not fresh say why, apart from each other', () => {
  const parts = unreadParts(cluster);
  expect(parts.map((part) => part.part)).toEqual(['pgs', 'usage']);
  expect(partWords(parts[0]!)).toContain('refused');
  expect(partWords(parts[0]!)).toContain('pg dump pgs_brief');
  expect(partWords(parts[1]!)).toContain('2026-12-27T10:00:00.000Z');
});
