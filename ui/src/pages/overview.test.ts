import { expect, test } from 'vitest';

import type { ClusterBody } from '../ceph';
import { problemLinks } from './overview';

const links = (counts: object) => problemLinks({ counts } as unknown as ClusterBody);

test('the Overview leads to the lists that hold what is wrong, and only to those', () => {
  expect(links({ osds: { total: 20, up: 17, in: 19 }, problem_pgs: { total: 1, truncated: false } })).toEqual([
    { page: 'list-osd', text: 'OSDs: 3 down, 1 out' },
    { page: 'list-pg', text: '1 placement group with a problem' },
  ]);
  expect(links({ osds: { total: 20, up: 20, in: 20 }, problem_pgs: { total: 0, truncated: false } })).toEqual([]);
  // Not read is not "nothing wrong", but the counts say that already: there is no number to lead to.
  expect(links({})).toEqual([]);
});
