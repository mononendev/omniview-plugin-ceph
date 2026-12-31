import { expect, test } from 'vitest';

import { absentWord, freshnessCue, isStale, partLabel, partRole, PART_LABEL, PART_ROLE, partWords, timeWords, type AnswerData, type ClusterBody, type PartBody, type PartState } from '../ceph';
import { listSummary } from '../kinds/pages';
import { osdState } from './crush';
import { countItems, healthLine, healthState, noActions, partsLine } from '../pages/overview';
import { ageOf, isSettled, oldestOf, readKey, troubleOf, withHeld, withHeldDoubt, withLate } from './freshness';

const THEN = '2026-12-27T08:59:00Z';
const BEFORE = '2026-12-27T08:45:00Z';
const SINCE = '2026-12-27T09:00:00Z';
const NOW = '2026-12-27T12:00:00Z';

const part = (name: string, state: PartState = 'ok', over: Partial<PartBody> = {}): PartBody => ({ part: name, state, commands: [name], ...(state === 'stale' ? { data_at: THEN } : {}), ...over });

const cluster = (over: Partial<ClusterBody> = {}): ClusterBody => ({
  fsid: 'f', release: { major: 19, name: 'squid', mixed: false }, connection: { state: 'ok' }, manager: { state: 'ok' }, flags: [], health: { status: 'HEALTH_OK', checks: [] },
  counts: { osds: { total: 3, up: 3, in: 3 }, pools: 1, problem_pgs: { total: 0, truncated: false }, mons: { total: 3, in_quorum: 3 }, mgrs: 2 }, parts: ['status', 'osdmap', 'pgs', 'usage'].map((name) => part(name)), ...over,
});
const old = ['status', 'osdmap', 'pgs', 'usage'].map((name) => part(name, 'stale'));
const lost = cluster({ connection: { state: 'lost', since: SINCE }, parts: old });
const noQuorum = cluster({ connection: { state: 'no_quorum', since: SINCE }, parts: old });
const noManager = cluster({ manager: { state: 'none', since: SINCE }, parts: [part('status'), part('osdmap'), part('pgs', 'stale', { cause: 'no_active_manager' }), part('usage', 'stale', { data_at: BEFORE })] });
const starting = cluster({ counts: {}, parts: [part('status'), part('osdmap', 'pending'), part('pgs', 'pending'), part('usage', 'pending'), part('mons', 'pending'), part('mgrs', 'pending')] });

const fresh: AnswerData = { at: NOW, oldest_at: NOW, connection: { state: 'ok' }, stale: false, parts: ['osdmap', 'pgs', 'usage', 'pool_usage'] };
const stale: AnswerData = { at: THEN, oldest_at: BEFORE, connection: { state: 'lost', since: SINCE }, stale: true, parts: ['osdmap', 'pgs', 'usage', 'pool_usage'] };

test('each way to lose the cluster says what is old, since when and why', () => {
  expect(troubleOf(cluster())).toBeUndefined();
  expect(troubleOf(starting)).toBeUndefined();
  expect(troubleOf(lost)).toMatchObject({ kind: 'lost', title: 'The connection is lost', since: SINCE, partly: false });
  expect(troubleOf(noQuorum)).toMatchObject({ kind: 'no_quorum', tone: 'error', title: 'The monitors do not answer', since: SINCE });
  for (const trouble of [troubleOf(lost), troubleOf(noQuorum)]) {
    expect(trouble!.text).toContain(`since ${timeWords(SINCE)}`);
    expect(trouble!.text).toContain(`from ${timeWords(THEN)} or before`);
  }
  expect(troubleOf(noManager)).toMatchObject({ kind: 'no_manager', since: SINCE, partly: true });
  expect(troubleOf(noManager)!.text).toContain(`from ${timeWords(BEFORE)} or later`);
  expect(troubleOf(cluster({ connection: { state: 'mismatch', since: SINCE } }))).toMatchObject({ kind: 'mismatch', tone: 'error', title: 'Another cluster answers' });
  // The status alone is old, for another reason such as a timeout.
  expect(troubleOf(cluster({ parts: [part('status', 'stale', { cause: 'timeout' }), part('osdmap')] }))).toMatchObject({ kind: 'old' });
});

test('the header never calls old data healthy', () => {
  expect(healthState(cluster()).label).toBe('Healthy');
  for (const body of [lost, noQuorum, cluster({ parts: [part('status', 'stale')] }), cluster({ connection: { state: 'mismatch' } })]) {
    expect(healthState(body)).toEqual({ label: 'Health not known now', role: 'attention' });
    expect(healthLine(body)).toMatch(/^At .*: Ceph raised no health check/);
  }
  expect(healthState(cluster({ health: undefined }))).toEqual({ label: 'Health not read', role: 'info' });
});

test('"Nothing needs an action" is said only from data that is all there and current', () => {
  expect(noActions(cluster(), undefined, fresh)).toEqual({ label: 'Nothing needs an action', role: 'healthy' });
  for (const body of [lost, noQuorum, noManager]) expect(noActions(body, troubleOf(body), stale)).toMatchObject({ role: 'info', label: expect.not.stringContaining('Nothing needs an action') });
  // The answer can be older than the record of the cluster.
  expect(noActions(cluster(), undefined, stale).role).toBe('info');
  expect(noActions(starting, undefined, fresh)).toEqual({ label: 'Nothing so far: 5 parts of the cluster are not read yet', role: 'info' });
  expect(noActions(cluster({ parts: [part('status'), part('pgs', 'denied')] }), undefined, fresh)).toEqual({ label: 'Nothing in what was read needs an action. Not in it: Placement groups', role: 'info' });
  expect(noActions(cluster({ parts: [part('status'), part('progress', 'unsupported')] }), undefined, fresh).role).toBe('healthy');
});

test('a part that was not read yet is neutral, and only what went wrong is red', () => {
  expect(PART_ROLE.pending).toBe('stopped');
  expect(PART_ROLE.failed).toBe('error');
  expect(PART_LABEL.pending).not.toBe(PART_LABEL.failed);
  expect(partWords(part('pgs', 'pending'))).not.toContain('could not');
  expect(partWords(part('pgs', 'failed', { cause: 'timeout' }))).toContain('could not be read: the command took too long');
  expect(partWords(part('pgs', 'stale', { cause: 'no_active_manager' }))).toContain('could not be read again: no manager is active');
  // Without a manager its parts are never asked for: they are not on their way.
  const blocked = cluster({ manager: { state: 'none', since: SINCE }, parts: [part('status'), part('pgs', 'pending', { cause: 'no_active_manager' })] });
  expect(partWords(blocked.parts[1]!)).toContain('It was not read yet: no manager is active');
  expect(partsLine(blocked)).toBe('1 of 2 parts is not fresh');
  expect(noActions(blocked, undefined, fresh).label).toContain('Not in it: Placement groups');
  expect(partsLine(starting)).toBe('5 of 6 parts are not read yet');
  expect(partsLine(cluster({ parts: [part('status'), part('pgs', 'pending'), part('usage', 'failed')] }))).toBe('1 of 3 parts is not read yet, 1 is not fresh');
});

test('a count that is not there says why, and never what could be the state of what it counts', () => {
  const values = (body: ClusterBody) => countItems(body).map((item) => item.value);
  expect(new Set(values(starting))).toEqual(new Set(['Not read yet']));
  const broken = cluster({ counts: {}, parts: ['osdmap', 'pgs', 'mons', 'mgrs'].map((name) => part(name, 'failed')) });
  expect(new Set(values(broken))).toEqual(new Set(['Not read']));
  expect(absentWord({ unread: [{ part: 'usage', state: 'pending' }] }, 'usage')).toBe('Not read yet');
});

test('a manager that is there but not active is not counted as well', () => {
  expect(countItems(noManager).find((item) => item.label === 'Managers')).toMatchObject({ value: 2, note: 'None is active', tone: 'error' });
  expect(countItems(cluster()).find((item) => item.label === 'Managers')).not.toHaveProperty('note');
});

test('an answer is old when what it was computed from is old, and only then', () => {
  expect(ageOf(fresh, cluster())).toBeUndefined();
  expect(ageOf(undefined, lost)).toBeUndefined();
  expect(ageOf(stale, lost)).toMatchObject({ kind: 'old', text: expect.stringContaining(timeWords(BEFORE)!) });
  expect(ageOf({ ...stale, connection: { state: 'ok' } }, noManager)?.kind).toBe('old');
  expect(ageOf({ ...fresh, stale: true }, starting)).toMatchObject({ kind: 'incomplete' });
  // A denied part makes an answer less sure, not old.
  expect(ageOf({ ...fresh, stale: true }, cluster({ parts: [part('osdmap'), part('pgs', 'denied')] }))).toBeUndefined();
});

test('a list says over its rows that it is old, or that it is cut', () => {
  expect(listSummary(undefined, undefined, undefined)).toBeUndefined();
  const unread = [{ part: 'osdmap', state: 'stale' as const, data_at: THEN }, { part: 'usage', state: 'stale' as const, data_at: BEFORE }];
  expect(oldestOf(unread)).toBe(BEFORE);
  expect(listSummary(troubleOf(lost), { unread }, undefined)!.stats).toMatchObject([{ value: 'Connection lost', note: `Since ${timeWords(SINCE)}` }, { value: timeWords(BEFORE) }]);
  // The monitors report this list: a manager that is away does not make it old.
  expect(listSummary(troubleOf(noManager), {}, undefined)!.stats).toMatchObject([{ value: 'No active manager' }, { value: 'Is current' }]);
  expect(listSummary(undefined, {}, { total: 4812, listed: 2000 })!.stats).toMatchObject([{ value: '2,000 of 4,812' }]);
  // One part is old while the cluster answers.
  expect(listSummary(undefined, { unread }, undefined)!.stats).toMatchObject([{ value: 'OSD map and CRUSH map', note: `From ${timeWords(BEFORE)} or later` }]);
});

test('data that is only being renewed is told quietly everywhere', () => {
  for (const cause of ['changed', 'interrupted']) {
    const renewed = part('osdmap', 'stale', { cause });
    const body = cluster({ parts: [part('status'), renewed, part('pgs'), part('usage')] });
    expect(partLabel(renewed)).toBe('Updating');
    expect(partRole(renewed)).toBe('info');
    expect(partWords(renewed)).toContain('read again in a moment');
    expect(troubleOf(body)).toBeUndefined();
    expect(healthState(body).label).toBe('Healthy');
    expect(partsLine(body)).toBe('1 of 4 parts is being updated, the others are fresh');
    expect(listSummary(undefined, { unread: [renewed] }, undefined)).toBeUndefined();
    expect(freshnessCue({ unread: [renewed] })).toBeUndefined();
    expect(noActions(body, undefined, { ...fresh, stale: true })).toEqual({ label: 'Nothing in what was read needs an action. Newer data is on its way', role: 'info' });
    const age = ageOf({ ...fresh, stale: true }, body);
    expect(age?.kind).toBe('updating');
    expect(isSettled(age)).toBe(true);
  }
  // One part that is really old beside it is still told.
  const mixed = cluster({ parts: [part('status'), part('osdmap', 'stale', { cause: 'changed' }), part('pgs', 'stale', { cause: 'timeout' }), part('usage')] });
  expect(ageOf({ ...fresh, stale: true }, mixed)?.kind).toBe('old');
  expect(partsLine(mixed)).toBe('1 of 4 parts is not fresh');
  expect(freshnessCue({ unread: mixed.parts.slice(1, 3) })).toBe('Placement groups: old');
});

test('an answer that is behind the record of the cluster is being updated, not doubtful', () => {
  expect(ageOf({ ...fresh, stale: true }, cluster())?.kind).toBe('updating');
  expect(ageOf({ ...fresh, stale: true, connection: { state: 'lost', since: SINCE } }, cluster())?.kind).toBe('old');
});

test('a part has data when it is current or old, and the time is that of the cluster', () => {
  const at = { data_as_of: NOW };
  expect(readKey(cluster({ ...at }), 'osdmap')).toBe(NOW);
  expect(readKey(cluster({ ...at, parts: [part('osdmap', 'stale')] }), 'osdmap')).toBe(NOW);
  for (const state of ['pending', 'failed', 'denied'] as const) expect(readKey(cluster({ ...at, parts: [part('osdmap', state)] }), 'osdmap')).toBeUndefined();
  expect(readKey(undefined, 'osdmap')).toBeUndefined();
});

test('a held mark keeps the new numbers and never calls them verified', () => {
  const answer = { data: fresh, reliability: 'verified', check: { reliability: 'verified', epoch: 2 }, pools: [{ name: 'a', pgs: 8, reliability: 'verified' }, { name: 'b', pgs: 8, reliability: 'unreliable' }] };
  const held = withHeldDoubt(answer);
  expect(JSON.stringify(held)).not.toContain('"verified"');
  expect(held.pools).toMatchObject([{ pgs: 8, reliability: 'unverified' }, { reliability: 'unreliable' }]);
  expect(ageOf(held.data, cluster())?.kind).toBe('updating');
  // Answers without a verdict, such as the next actions, are only marked.
  expect(withHeldDoubt({ data: fresh, actions: [1] })).toEqual({ data: { ...fresh, stale: true }, actions: [1] });
  const marked = withHeld(cluster(), ['osdmap']);
  expect(marked.parts.map(partLabel)).toEqual(['Read', 'Updating', 'Read', 'Read']);
  // What is really wrong is not covered by the held mark.
  expect(withHeld(cluster({ parts: [part('osdmap', 'denied')] }), ['osdmap']).parts[0]!.state).toBe('denied');
});

test('data that waits too long for its renewal says its time and why, and its raw states are old', () => {
  for (const [cause, why] of [['changed', 'has a newer version'], ['interrupted', 'was interrupted']] as const) {
    const waiting = part('osdmap', 'stale', { cause });
    const body = cluster({ parts: withLate([part('status'), waiting, part('pgs')], ['osdmap']) });
    const late = body.parts[1]!;
    expect([partLabel(late), partRole(late)]).toEqual(['Old', 'attention']);
    expect(partWords(late)).toContain(why);
    expect(partWords(late)).toContain(timeWords(THEN));
    const trouble = troubleOf(body)!;
    expect(trouble).toMatchObject({ kind: 'late', tone: 'warning', partly: true });
    for (const words of [why, timeWords(THEN)!, 'OSD map and CRUSH map']) expect(trouble.text).toContain(words);
    const age = ageOf({ ...fresh, oldest_at: THEN, stale: true }, body)!;
    expect(age.kind).toBe('old');
    expect(age.text).toContain(why);
    expect(age.text).toContain(timeWords(THEN));
    expect(noActions(body, trouble, { ...fresh, stale: true }).label).toContain('is not known');
    const osd = { up: true, in: true, exists: true, destroyed: false };
    expect(osdState({ ...osd, unread: [waiting] })).toEqual({ label: 'up, in', role: 'healthy' });
    expect(osdState({ ...osd, unread: withLate([waiting], ['osdmap']) })).toEqual({ label: 'up, in (old)', role: 'info' });
    expect(osdState({ ...osd, up: false, unread: withLate([waiting], ['osdmap']) })).toEqual({ label: 'down, in (old)', role: 'error' });
    // Another part that is late says nothing of the state.
    expect(osdState({ ...osd, unread: withLate([part('usage', 'stale', { cause })], ['usage']) }).label).toBe('up, in');
  }
  expect(isStale({ unread: [part('osdmap', 'denied', { data_at: THEN })] }, 'osdmap')).toBe(true);
  expect(isStale({ unread: [part('osdmap', 'denied')] }, 'osdmap')).toBe(false);
});

test('a cluster that keeps changing says so with the time, and its data is not called old', () => {
  const body = cluster({ restless: true, parts: [part('status'), part('osdmap', 'stale', { cause: 'changed' }), part('pgs')] });
  const age = ageOf({ ...fresh, oldest_at: THEN, stale: true }, body)!;
  expect(age.kind).toBe('updating');
  expect(age.text).toContain('keeps changing');
  expect(age.text).toContain(timeWords(THEN));
  expect(partsLine(body)).toContain('keeps changing');
  expect(troubleOf(body)).toBeUndefined();
});

test('an answer that is not computed again although the cluster is current is old', () => {
  expect(ageOf({ ...fresh, stale: true, late: true }, cluster())).toMatchObject({ kind: 'old', text: expect.stringContaining('not again since') });
});

test('an answer that lacks a part for good is not told as updating or old: the part itself says why', () => {
  // `stale` of the backend is true for as long as a part that the answer uses is refused or not offered.
  const lacking = { ...fresh, stale: true };
  for (const late of [{}, { late: true as const }]) {
    for (const state of ['denied', 'unsupported', 'failed'] as const) {
      const parts = ['status', 'health', 'osdmap', 'pgs', 'usage', 'pool_usage', 'metadata', 'devices'].map((name) => part(name));
      expect(ageOf({ ...lacking, ...late, parts: ['status', 'osdmap', 'balancer', 'crashes'] }, cluster({ parts: [...parts, part('balancer'), part('crashes', state)] }))).toBeUndefined();
      expect(ageOf({ ...lacking, ...late, parts: ['status', 'osdmap', 'config'] }, cluster({ parts: [...parts, part('config', state)] }))).toBeUndefined();
    }
  }
  const unsupported = cluster({ parts: [...cluster().parts, part('balancer', 'unsupported')] });
  expect(noActions(unsupported, undefined, { ...lacking, parts: ['status', 'osdmap', 'balancer'] })).toEqual({ label: 'Nothing needs an action', role: 'healthy' });
});

test('a status that is late while the broker is uploaded says that the link is busy, never that the connection is lost', () => {
  const busy = troubleOf(cluster({ connection: { state: 'no_answer', since: SINCE, busy: true }, parts: old }));
  expect(busy).toMatchObject({ title: 'The link is busy', tone: 'info' });
  expect(busy?.text).toMatch(/not lost/);
  expect(busy?.text).not.toMatch(/No answer from/);
  expect(troubleOf(cluster({ connection: { state: 'no_answer', since: SINCE }, parts: old }))).toMatchObject({ title: 'The cluster does not answer in time' });
});
