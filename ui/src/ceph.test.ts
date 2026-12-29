import { expect, test } from 'vitest';

import { absentWord, clusterOf, formatBytes, formatPercent, partWords, rateWords, unreadParts, type ClusterBody } from './ceph';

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
  expect(partWords(parts[1]!)).toContain(new Date('2026-12-27T10:00:00Z').toLocaleString());
});

test('a value that is absent is told by why it is absent', () => {
  const body = { unread: [{ part: 'usage', state: 'denied' as const }, { part: 'metadata', state: 'unsupported' as const }, { part: 'pool_io', state: 'stale' as const }] };
  expect(absentWord(body, 'usage')).toBe('Denied');
  expect(absentWord(body, 'metadata')).toBe('Not offered');
  expect(absentWord(body, 'pool_io')).toBeUndefined();
  expect(absentWord(body, 'autoscale')).toBeUndefined();
});

test('a use that is not zero is not shown as zero', () => {
  expect(formatPercent(0)).toBe('0%');
  expect(formatPercent(0.02)).toBe('<0.1%');
});
