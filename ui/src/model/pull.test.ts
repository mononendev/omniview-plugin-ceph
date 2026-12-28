import { expect, test } from 'vitest';

import type { Pull } from '../ceph';
import { askCeph, askWords, mustStay, pullTold, type PullFacts } from './pull';

const facts = (over: Partial<PullFacts> = {}): PullFacts => ({ aged: false, flags: [], osds: [{ id: 4, up: false, in: true }], ...over });
const pull = (verdict: Pull['verdict'], over: Partial<Pull> = {}): Pull => ({ verdict, osds: [4], ...over });

test('the last copy is told as an order, with how many placement groups', () => {
  expect(pullTold(pull('last_copy', { pgs: 12 }), facts())).toMatchObject({ keep: true, state: { role: 'error' }, title: 'Do not pull: 12 placement groups have no other complete copy' });
  expect(pullTold(pull('last_copy', { pgs: 12, reason: '12 placement groups have no other complete copy.' }), facts()).text).not.toMatch(/no other/);
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts()).title).toBe('Do not pull: 1 placement group has no other complete copy');
});

test('an OSD that is down must run again; one that runs must first give its data away, since a pool with one copy never gets another by waiting', () => {
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts()).text).toMatch(/First get osd\.4 to run again/);
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts({ osds: [{ id: 4, up: true, in: true }] })).text).toMatch(/First take osd\.4 out of the cluster, keep it running/);
});

test('what may be the last copy is told as an order too', () => {
  expect(pullTold(pull('maybe_last', { reason: '3 placement groups are down.' }), facts())).toMatchObject({ keep: true, state: { role: 'error' }, text: expect.stringMatching(/^3 placement groups are down\. /) });
});

test.each([
  [[], /when it marks osd\.4 out/],
  [['noout'], /noout is set.*waiting alone does not help/],
  [['norecover'], /norecover is set.*waiting alone does not help/],
  [['nobackfill', 'noout'], /nobackfill is set.*waiting alone does not help/],
])('with the flags %j, "wait for recovery" says whether waiting helps', (flags, words) => {
  const told = pullTold(pull('missing', { pgs: 5 }), facts({ flags }));
  expect(told.title).toBe('Copies are missing: wait for recovery');
  expect(told.text).toMatch(words);
});

test('good news names an OSD that still runs on the disk', () => {
  expect(pullTold(pull('elsewhere'), facts({ osds: [{ id: 4, up: true, in: false }] })).text).toMatch(/osd\.4 still runs on it: stop it before/);
  expect(pullTold(pull('elsewhere'), facts())).toMatchObject({ keep: false, state: { role: 'healthy' }, title: 'Ceph holds all its data elsewhere' });
});

test.each(['elsewhere', 'in_use'] as const)('%s by old data is not known, and a missing verdict is not known either', (verdict) => {
  expect(pullTold(pull(verdict), facts({ aged: true }))).toMatchObject({ title: 'Not known if data would be lost', state: { role: 'attention' } });
  expect(pullTold(undefined, facts()).title).toBe('Not known if data would be lost');
});

test.each(['last_copy', 'maybe_last', 'missing'] as const)('%s stays a warning when the data is old', (verdict) => {
  expect(pullTold(pull(verdict), facts({ aged: true })).title).toBe(pullTold(pull(verdict), facts()).title);
});

test('Ceph is asked for all OSDs of the disk at once', () => {
  expect(askCeph([1, 2])).toEqual(['ceph osd safe-to-destroy osd.1 osd.2']);
  expect(askCeph([])).toEqual([]);
});

test('the words before the command never speak of a pull unless the data is safe', () => {
  for (const verdict of ['last_copy', 'maybe_last', 'missing', 'in_use', 'unknown'] as const) expect(askWords(pullTold(pull(verdict), facts()))).not.toMatch(/pull/);
  expect(askWords(pullTold(pull('elsewhere'), facts({ aged: true })))).not.toMatch(/pull/);
  expect(askWords(pullTold(pull('elsewhere'), facts()))).toMatch(/right before you pull/);
});

test('a danger that only an OSD of unknown place could bring is not known: no order, and no good news', () => {
  const told = pullTold(pull('maybe_last', { assumed: [50], reason: 'If osd.50 also uses this drive: 2 placement groups have no other complete copy.' }), facts());
  expect(told).toMatchObject({ keep: false, title: 'Not known if data would be lost', text: expect.stringMatching(/^If osd\.50 also uses this drive/) });
  expect(mustStay(pull('maybe_last', { assumed: [50] }))).toBe(false);
  expect(mustStay(pull('maybe_last'))).toBe(true);
});
