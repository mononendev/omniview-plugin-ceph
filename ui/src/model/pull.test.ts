import { expect, test } from 'vitest';

import type { ClusterBody, Pull } from '../ceph';
import { askCeph, askWords, carefulWords, holdsLast, mustStay, pullTold, stayWords, type PullFacts } from './pull';

const facts = (over: Partial<PullFacts> = {}): PullFacts => ({ aged: false, flags: [], osds: [{ id: 4, up: false, in: true }], ...over });
const pull = (verdict: Pull['verdict'], over: Partial<Pull> = {}): Pull => ({ verdict, osds: [4], ...over });

test('the last copy is told as an order, with how many placement groups', () => {
  expect(pullTold(pull('last_copy', { pgs: 12 }), facts())).toMatchObject({ keep: true, state: { role: 'error' }, title: 'Do not pull: 12 placement groups have no other complete copy' });
  expect(pullTold(pull('last_copy', { pgs: 12, reason: '12 placement groups have no other complete copy.' }), facts()).text).not.toMatch(/no other/);
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts()).title).toBe('Do not pull: 1 placement group has no other complete copy');
});

test('an OSD that is down must run again; one that runs must first give its data away, since a pool with one copy never gets another by waiting', () => {
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts()).text).toMatch(/First get osd\.4 to run again/);
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts({ osds: [{ id: 4, up: true, in: true }] })).text).toMatch(/Take osd\.4 out of the cluster, keep it running/);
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

test('copies that the rule cannot place with the OSDs that are left are not waited for', () => {
  const told = pullTold(pull('missing', { pgs: 33, cannot_place: { pgs: 33, down: [2] } }), facts({ osds: [{ id: 2, up: false, in: false }] }));
  expect(told.title).toBe('Copies are missing: waiting does not bring them back');
  expect(told.text).toMatch(/Ceph cannot place every copy with the OSDs it has: waiting does not help\. Bring osd\.2 back, or add an OSD where the rule can use it\./);
  expect(told.text).not.toMatch(/wait for recovery|marks .* out/);
  expect(pullTold(pull('missing', { pgs: 1, cannot_place: { pgs: 1, down: [] } }), facts()).text).toMatch(/waiting does not help\. Add an OSD where the rule can use it\./);
});

test('a down OSD that Ceph keeps in says why, and the way on depends on whether the rule has room without it', () => {
  const kept = pullTold(pull('missing', { pgs: 33, cannot_place: { pgs: 33, down: [2], stays_in: 'every OSD of shelf2 is down, and Ceph does not mark out the OSDs of a down shelf or larger' } }), facts({ osds: [{ id: 2, up: false, in: true }] }));
  expect(kept.title).toBe('Copies are missing: waiting does not bring them back');
  expect(kept.text).toMatch(/Ceph does not mark osd\.2 out by itself: every OSD of shelf2 is down, .*: waiting does not help\. Bring osd\.2 back, or add an OSD where the rule can use it\./);
  expect(kept.text).not.toMatch(/when it marks/);
  const room = pullTold(pull('missing', { pgs: 1, cannot_place: { pgs: 1, down: [2], stays_in: 'x', room: true } }), facts());
  expect(room.text).toMatch(/Bring osd\.2 back\. If that is not possible, look in the failure simulator first/);
  expect(room.text).not.toContain('ceph osd out');
});

test('where only some groups cannot be placed, the others are still waited for, and a flag is said too', () => {
  const some = pullTold(pull('missing', { pgs: 5, cannot_place: { pgs: 2, down: [2] } }), facts());
  expect(some.title).toBe('Copies are missing: waiting brings back only some of them');
  expect(some.text).toMatch(/cannot place every copy of 2 placement groups with the OSDs it has: waiting does not help them\. Bring osd\.2 back.*when it marks osd\.4 out/);
  const flagged = pullTold(pull('missing', { pgs: 2, cannot_place: { pgs: 2, down: [2] } }), facts({ flags: ['norecover'] }));
  expect(flagged.text).toMatch(/waiting does not help\. Bring osd\.2 back.*norecover is set/);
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
  expect(askCeph(pull('missing', { osds: [1, 2] }))).toEqual(['ceph osd safe-to-destroy osd.1 osd.2']);
  expect(askCeph(pull('stops_io', { osds: [1, 2] }))).toEqual(['ceph osd ok-to-stop osd.1 osd.2', 'ceph osd safe-to-destroy osd.1 osd.2']);
  expect(askCeph(pull('unknown', { osds: [] }))).toEqual([]);
});

test('the words before the command never speak of a pull unless the data is safe', () => {
  for (const verdict of ['last_copy', 'maybe_last', 'stops_io', 'missing', 'in_use', 'unknown'] as const) expect(askWords(pullTold(pull(verdict), facts()))).not.toMatch(/pull/);
  expect(askWords(pullTold(pull('elsewhere'), facts({ aged: true })))).not.toMatch(/pull/);
  expect(askWords(pullTold(pull('elsewhere'), facts()))).toMatch(/right before you pull/);
});

test('a danger that only an OSD of unknown place could bring is not known: no order, and no good news', () => {
  const told = pullTold(pull('maybe_last', { assumed: [50], reason: 'If osd.50 also uses this drive: 2 placement groups have no other complete copy.' }), facts());
  expect(told).toMatchObject({ keep: false, title: 'Not known if data would be lost', text: expect.stringMatching(/^If osd\.50 also uses this drive/) });
  expect(mustStay(pull('maybe_last', { assumed: [50] }))).toBe(false);
  expect(mustStay(pull('maybe_last'))).toBe(true);
});

const UP = { osds: [{ id: 4, up: true, in: true }] };

test('a pull that stops clients is an order for now, in other words than a loss of data', () => {
  const told = pullTold(pull('stops_io', { pgs: 5 }), facts(UP));
  expect(told).toMatchObject({ keep: true, state: { role: 'error' }, title: 'Do not pull now: 5 placement groups stop I/O until recovery ends', text: expect.stringMatching(/Take osd\.4 out of the cluster, keep it running/) });
  expect(told.text).not.toMatch(/lost/);
  expect(pullTold(pull('stops_io', { pgs: 1 }), facts(UP)).title).toMatch(/1 placement group stops I\/O/);
  expect([stayWords(pull('stops_io')), stayWords(pull('last_copy')), stayWords(pull('missing')), stayWords(pull('stops_io', { assumed: [50] }))]).toEqual(['Not now', 'Do not pull', undefined, undefined]);
  expect([mustStay(pull('stops_io')), holdsLast(pull('stops_io'))]).toEqual([true, false]);
});

test.each([[['noout'], /recovery does not start by itself/], [['norecover', 'noout'], /waiting alone does not help/], [[], /elsewhere\.$/]])('with the flags %j, "until recovery ends" says whether it ends', (flags, words) => {
  expect(pullTold(pull('stops_io', { pgs: 5 }), facts({ ...UP, flags })).text).toMatch(words);
});

test('every verdict that a person may act on is told to be for one disk alone', () => {
  expect((['last_copy', 'maybe_last', 'stops_io', 'missing', 'in_use', 'elsewhere', 'unknown'] as const).filter((verdict) => pullTold(pull(verdict), facts()).alone)).toEqual(['missing', 'in_use', 'elsewhere']);
});

test('a last copy also says how many placement groups stop with it', () => {
  expect(pullTold(pull('last_copy', { pgs: 1, stops_io: 9 }), facts()).text).toMatch(/lost for good\. 9 placement groups stop I\/O too\. First get/);
  // The reason of `maybe_last` says it already.
  expect(pullTold(pull('maybe_last', { reason: 'It is down. 1 placement group falls below min_size and stops I/O.', stops_io: 1 }), facts()).text).toBe('It is down. 1 placement group falls below min_size and stops I/O. Treat the disk as the last copy until this is settled.');
});

test('good news about a disk whose OSDs are not all known is not told as sure', () => {
  const told = pullTold(pull('elsewhere', { partial: true }), facts());
  expect(told).toMatchObject({ state: { role: 'info' }, alone: true, text: expect.stringMatching(/Other OSDs may be on this disk/) });
  expect(askWords(told)).not.toMatch(/pull/);
  expect(pullTold(pull('in_use', { partial: true, pgs: 3 }), facts()).text).toMatch(/Other OSDs may be on this disk/);
});

test('an OSD that is out already is not asked to be taken out', () => {
  const out = facts({ osds: [{ id: 4, up: true, in: false }] });
  for (const verdict of ['last_copy', 'stops_io'] as const) {
    const { text } = pullTold(pull(verdict, { pgs: 2 }), out);
    expect(text).not.toMatch(/take (osd\.4|the OSD) out/i);
    expect(text).toMatch(/osd\.4 is out already: keep it running, and wait until Ceph holds the data elsewhere/);
  }
  const both = facts({ osds: [{ id: 4, up: true, in: false }, { id: 5, up: true, in: true }] });
  expect(pullTold(pull('last_copy', { pgs: 2, osds: [4, 5] }), both).text).toMatch(/Take osd\.5 out of the cluster, keep osd\.4, osd\.5 running, and wait/);
});

test('verdicts that are careful only because Ceph does not say where the objects are say so', () => {
  const cluster = (details: string, pgs = 'ok') => ({ parts: [{ part: 'pgs', state: pgs }, { part: 'pg_details', state: details, ...(details === 'failed' ? { cause: 'timeout' } : {}) }] }) as unknown as ClusterBody;
  expect(carefulWords(cluster('denied'))).toMatch(/^The key of this connection may not run ceph pg ls/);
  expect(carefulWords(cluster('failed'))).toMatch(/was not read/);
  expect([carefulWords(cluster('ok')), carefulWords(cluster('pending')), carefulWords(cluster('denied', 'failed')), carefulWords(undefined)]).toEqual([undefined, undefined, undefined, undefined]);
});

test('a disk in use whose OSDs are out is told as one that data is moving off', () => {
  const { text } = pullTold(pull('in_use', { pgs: 14 }), facts({ osds: [{ id: 4, up: true, in: false }] }));
  expect(text).toMatch(/osd\.4 is out, and data is moving off this disk or waits for its turn: keep it running, and wait until Ceph holds the data elsewhere/);
  expect(text).not.toMatch(/found no place|empty it first/);
  // An OSD that is in still has to be taken out, and other verdicts do not say whether data moves.
  expect(pullTold(pull('in_use', { pgs: 14 }), facts({ osds: [{ id: 4, up: true, in: false }, { id: 5, up: true, in: true }] })).text).toMatch(/Take osd\.5 out/);
  expect(pullTold(pull('last_copy', { pgs: 1 }), facts({ osds: [{ id: 4, up: true, in: false }] })).text).not.toMatch(/is moving/);
});

test.each([[['nobackfill'], /the flag nobackfill is set/], [['norebalance'], /the flag norebalance is set/], [['norecover'], /the flag norecover is set/], [['nobackfill', 'norebalance'], /the flags nobackfill and norebalance are set/], [['norebalance', 'nobackfill', 'norecover'], /the flags norecover, nobackfill and norebalance are set/]])('with %j nothing moves off a disk whose OSDs are out, and waiting is not the advice', (flags, words) => {
  const { text } = pullTold(pull('in_use', { pgs: 14 }), facts({ flags, osds: [{ id: 4, up: true, in: false }] }));
  expect(text).toMatch(words);
  expect(text).toMatch(/osd\.4 is out, but Ceph does not move the data off this disk while .* Unset .* first/);
  expect(text).not.toMatch(/data is moving|waiting alone/);
});

test('norebalance is told where an OSD must be taken out', () => {
  for (const verdict of ['last_copy', 'stops_io', 'in_use'] as const) expect(pullTold(pull(verdict, { pgs: 2 }), facts({ flags: ['norebalance'], osds: [{ id: 4, up: true, in: true }] })).text).toMatch(/The flag norebalance is set, which can keep the data from moving/);
});

test.each(['last_copy', 'stops_io', 'in_use', 'elsewhere', 'missing'] as const)('%s says how old its data were, and what changed since only where Ceph reports a change', (verdict) => {
  const running = facts({ osds: [{ id: 4, up: true, in: true }] });
  const text = (over: Partial<Pull>) => pullTold(pull(verdict, { pgs: 2, ...over }), running).text;
  expect(text({ read_ago_s: 20, changed_since_read: true })).toMatch(/Ceph's data were read 20 seconds before this verdict, pool settings included\. Ceph reports changes since, but none/);
  // The warnings can come from data that are not current, so they do not say that nothing changed.
  expect(text({ read_ago_s: 7 })).toMatch(['in_use', 'elsewhere', 'missing'].includes(verdict) ? /Ceph's data were read 7 seconds before this verdict, and Ceph has reported no change since\.$/ : /Ceph's data were read 7 seconds before this verdict\.$/);
  expect(text({ read_ago_s: 1 })).toMatch(/read 1 second before/);
  expect(text({ read_ago_s: 0 })).toMatch(/read less than a second before/);
  expect(text({ read_ago_s: 275 })).toMatch(/read 4 minutes before/);
  expect(text({})).not.toMatch(/before this verdict/);
});

test('the age is told once, also where a reason is shown, and not beside data that the page calls old', () => {
  const settled = "2 placement groups miss a copy. Ceph's data were read 20 s ago, pool settings included: Ceph reports changes since.";
  for (const verdict of ['missing', 'maybe_last'] as const) {
    expect(pullTold(pull(verdict, { reason: settled, read_ago_s: 20, changed_since_read: true }), facts()).text.match(/data were read/g)).toHaveLength(1);
    expect(pullTold(pull(verdict, { reason: '2 placement groups miss a copy.', read_ago_s: 7 }), facts()).text.match(/data were read 7 seconds before/g)).toHaveLength(1);
  }
  expect(pullTold(pull('elsewhere', { read_ago_s: 20 }), facts({ aged: true }))).toMatchObject({ state: { label: 'Not known' }, text: 'The data about the placement groups is old. Do not pull the disk until it is known.' });
  expect(pullTold(pull('maybe_last', { reason: 'The data is not current.', read_ago_s: 90 }), facts()).text).not.toMatch(/no change since/);
  // Nothing was read: there is no verdict whose data have an age.
  expect(pullTold(pull('unknown', { reason: 'The OSD map was not read.', read_ago_s: 0 }), facts()).text).not.toMatch(/before this verdict/);
});
