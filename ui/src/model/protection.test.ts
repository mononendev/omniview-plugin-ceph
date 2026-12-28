import { expect, test } from 'vitest';

import type { LossReport, PoolLoss } from '../ceph';
import { type Gaps, chosenOf, headline, leftIn, poolVerdict, recoversTold } from './loss';
import { lossWords, poolWarnings, protectionSummary, uncertainWords } from './protection';
import { level, loss, pool, survival } from './testing';

const osdRule = { id: 0, name: 'by_osd', type: 'replicated', steps: ['take default', 'choose firstn 0 type osd', 'emit'] };
const hostRule = { ...osdRule, name: 'by_host', steps: ['take default', 'chooseleaf firstn 0 type host', 'emit'] };
const hostLost = level('host', { verdict: 'data_lost', worst_group: 'hostA', pgs_lose_data: 15, pgs: 64, spread: [{ groups: 1, pgs: 15 }, { groups: 2, pgs: 49 }] });

test('a pool is told by the highest level of which one can be lost', () => {
  expect(protectionSummary(survival([level('osd'), level('host')]))).toMatchObject({ label: 'Survives 1 host', role: 'healthy' });
  expect(protectionSummary(survival([level('osd'), hostLost]))).toMatchObject({ label: 'Survives 1 OSD', role: 'attention' });
  expect(protectionSummary(survival([level('osd', { verdict: 'io_stops' })]))).toMatchObject({ label: 'No OSD can fail', role: 'error' });
  expect(protectionSummary(survival([], { error: 'refused' }))).toMatchObject({ label: 'Not computed', role: 'info' });
});

test('a good result that is not sure is never healthy and says why', () => {
  const good = [level('osd'), level('host')];
  expect(protectionSummary(survival(good, { reliability: 'unverified' }))).toMatchObject({ label: 'Survives 1 host (unconfirmed)', role: 'info' });
  expect(protectionSummary(survival(good, { reliability: 'unreliable' }))).toMatchObject({ role: 'info' });
  const vague = { verdict: 'uncertain' as const, uncertain: 3, uncertain_reason: 'state active+degraded' };
  expect(lossWords(level('host', vague), 'verified')).toEqual({ label: 'Not certain', role: 'info' });
  expect(protectionSummary(survival([level('osd', vague), level('host', vague)]))).toMatchObject({ label: 'Not certain', role: 'info' });
  expect(protectionSummary(survival([level('osd', vague), hostLost]))).toMatchObject({ label: 'Not certain', role: 'attention' });
  expect(poolWarnings(pool(), survival([level('osd', vague)]), osdRule, undefined)[0]).toMatchObject({ code: 'uncertain', reason: '3 placement groups are not known to be complete (state active+degraded), so what they survive is not certain.' });
  expect(lossWords(level('host', { approximate: true }), 'verified')).toEqual({ label: 'I/O continues (approximate)', role: 'info' });
  expect(lossWords(level('host', { error: 'no answer', verdict: 'uncertain' }), 'verified')).toEqual({ label: 'Unknown', role: 'info' });
  expect(poolVerdict(loss({ verdict: 'uncertain', uncertain: 1 }), 'outage').role).toBe('info');
  expect(lossWords(level('rack', { ...vague, verdict: 'io_stops' }), 'verified').label).not.toContain('safe');
  // Doubt does not make a bad result milder.
  expect(lossWords(hostLost, 'unverified').role).toBe('error');
});

test('a rule that spreads over OSDs is warned of with the host that holds every copy', () => {
  const warnings = poolWarnings(pool({ size: 2, min_size: 1 }), survival([level('osd'), hostLost]), osdRule, undefined);
  expect(warnings.map((warning) => warning.code)).toEqual(['host_gap', 'min_size_one']);
  expect(warnings[0]!.reason).toBe('15 placement groups of 64 lose data if the disks of hostA are lost. The rule spreads copies over OSDs, so it can put several on one host.');
});

test('placement groups on fewer hosts than the rule asks for are warned of', () => {
  const short = level('host', { spread: [{ groups: 2, pgs: 4 }, { groups: 3, pgs: 28 }] });
  expect(poolWarnings(pool(), survival([level('osd'), short]), hostRule, undefined).map((warning) => warning.code)).toEqual(['domain_short']);
  expect(poolWarnings(pool(), survival([level('osd'), level('host', { spread: [{ groups: 3, pgs: 32 }] })]), hostRule, undefined)).toEqual([]);
});

const report = (over: Partial<LossReport>): LossReport => ({ mode: 'permanent', osds: 1, already_down: 0, check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools: [loss()], ...over }) as LossReport;

test('the headline of a simulation is good only when every pool is sure', () => {
  expect(headline(report({})).tone).toBe('success');
  expect(headline(report({ pools: [loss(), loss({ name: 'x', verdict: 'uncertain', uncertain: 2 })] }))).toMatchObject({ tone: 'warning', title: 'What happens to 2 placement groups is not known' });
  expect(headline(report({ pools: [loss(), loss({ name: 'x', reliability: 'unverified' })] })).tone).toBe('info');
  expect(headline(report({ pools: [loss(), loss({ name: 'x', error: 'refused', verdict: 'uncertain' })] }))).toMatchObject({ tone: 'warning', title: 'What happens to 1 pool is not known' });
  expect(headline(report({ pools: [loss({ verdict: 'io_stops', pgs_lose_availability: 3 })] }))).toMatchObject({ tone: 'warning', title: 'I/O stops in 1 pool' });
  expect(headline(report({ pools: [loss({ verdict: 'uncertain', uncertain: 32 })] }))).toMatchObject({ tone: 'warning', title: 'It is not known what happens' });
  const both = headline(report({ pools: [loss({ verdict: 'io_stops', pgs_lose_availability: 3 }), loss({ name: 'x', verdict: 'uncertain', uncertain: 2 })] }));
  expect(both.text).not.toContain('No data is lost');
  expect(both.text).toContain('It can be worse: x has');
  expect(headline(report({ pools: [loss({ verdict: 'data_lost', pgs_lose_data: 1 }), loss({ verdict: 'io_stops', pgs_lose_availability: 3 })] })).tone).toBe('error');
});

test('placement groups that keep no copy known to be complete are the headline of a loss for good, whatever else happens', () => {
  const bare = loss({ name: 'x', verdict: 'uncertain', uncertain: 9, uncertain_all_lost: 4 });
  expect(headline(report({ pools: [loss(), bare] }))).toMatchObject({ tone: 'error', title: 'Data can be lost in 1 pool', text: expect.stringMatching(/^Without these disks, nothing shows that the data of 4 placement groups of x is complete\./) });
  // They can also keep enough copies that are not known to be whole, so no text says how many are left.
  for (const mode of ['permanent', 'outage'] as const) expect(headline(report({ mode, pools: [bare] })).text).not.toMatch(/no copy|too few/);
  const worse = headline(report({ pools: [loss({ name: 'x', verdict: 'io_stops', pgs_lose_availability: 3, uncertain: 9, uncertain_all_lost: 2 })] }));
  expect(worse).toMatchObject({ tone: 'error', title: 'Data can be lost in 1 pool', text: expect.stringContaining('I/O also stops in x') });
  expect(worse.text).not.toMatch(/No loss of data/);
  expect(poolVerdict(loss({ verdict: 'io_stops', uncertain_all_lost: 2 }), 'permanent')).toEqual({ label: 'Data can be lost', role: 'error' });
  expect(headline(report({ mode: 'outage', pools: [bare] })).tone).toBe('warning');
  expect(headline(report({ mode: 'outage', pools: [bare] })).text).toContain('I/O to them can stop until the OSDs are back');
  expect(headline(report({ pools: [loss({ verdict: 'data_lost', pgs_lose_data: 1 }), bare] })).text).toContain('Without these disks, nothing shows that the data of 4 more placement groups is complete.');
  expect(poolVerdict(bare, 'permanent')).toEqual({ label: 'Data can be lost', role: 'error' });
  expect(poolVerdict(bare, 'outage').label).toBe('I/O can stop');
  // A pool that the engine refuses is told by that, not as uncertain.
  expect(poolVerdict(loss({ verdict: 'uncertain', error: 'refused' }), 'outage').label).toBe('Not computed');
});

test('placement groups that stop I/O and can also lose their data are not counted as others', () => {
  const both = loss({ name: 'x', verdict: 'io_stops', pgs_lose_availability: 3, uncertain: 3, uncertain_all_lost: 3 });
  const { title, text } = headline(report({ mode: 'outage', pools: [both] }));
  expect(title).toBe('I/O stops in 1 pool');
  expect(text).toContain('Without these disks, nothing shows that the data of 3 placement groups is complete.');
  expect(poolVerdict(both, 'outage').label).toBe('I/O stops until they return');
  expect(poolVerdict(both, 'permanent')).toEqual({ label: 'Data can be lost', role: 'error' });
});

const NOT_CURRENT = 'the OSD map or the placement groups are not current';

test('a loss that only data from before shows is told as one that can be, and never as I/O that continues', () => {
  const old = loss({ name: 'x', verdict: 'may_lose_data', pgs_lose_data: 2, pgs_lose_availability: 2 });
  expect(poolVerdict(old, 'permanent')).toEqual({ label: 'Data can be lost', role: 'error' });
  const told = headline(report({ pools: [loss(), old] }));
  expect(told).toMatchObject({ tone: 'error', title: 'Data can be lost in 1 pool' });
  expect(told.text).toMatch(/2 placement groups of x kept too few copies or chunks without these disks when the data was read, which is not current now\./);
  expect(told.text).not.toMatch(/I\/O also stops/);
  const more = headline(report({ pools: [{ ...old, uncertain: 1, uncertain_all_lost: 1 }] }));
  expect(more.title).toBe('Data can be lost in 1 pool');
  expect(more.text).toMatch(/data of 1 placement group of x is complete\. 2 placement groups of x kept/);
});

test('a pool that can lose data and whose I/O stops is told as both', () => {
  const pool = loss({ name: 'x', verdict: 'may_lose_data', pgs_lose_availability: 3, uncertain: 1, uncertain_all_lost: 1 });
  expect(headline(report({ pools: [pool] })).text).toContain('I/O also stops in x');
  expect(headline(report({ pools: [{ ...pool, uncertain_all_lost: 0, down_may_need: { pgs: 1, osds: [3] } }] })).text).toContain('I/O also stops in x');
});

test('a result that is not certain only because the data is not current says that, and counts no placement groups', () => {
  const pool = loss({ name: 'x', verdict: 'uncertain', uncertain: 0, uncertain_reason: NOT_CURRENT });
  expect(poolVerdict(pool, 'outage')).toEqual({ label: 'Not certain', role: 'info' });
  expect(uncertainWords(pool)).toBe(`What happens is not certain: ${NOT_CURRENT}`);
  const told = headline(report({ pools: [pool] }));
  expect(told).toMatchObject({ tone: 'warning', title: 'What happens to x is not certain' });
  expect(told.text).toMatch(/^The OSD map or the placement groups are not current\./);
  expect(told.text).not.toMatch(/not clean|0 placement/);
  const beside = headline(report({ pools: [loss({ verdict: 'io_stops', pgs_lose_availability: 3 }), pool] })).text;
  expect(beside).toContain(`What happens to x is not certain: ${NOT_CURRENT}.`);
  expect(beside).not.toMatch(/It can be worse/);
  expect(recoversTold({ ...pool, recovery: { pgs_move: 0, pgs_short: 0, blocked_osds: [] } } as unknown as PoolLoss, false, undefined).role).not.toBe('healthy');
});

test('a recovery that Ceph does not start is not promised', () => {
  const recovery = (automatic: number) => ({ mark_out: { in: 6, automatic, reasons: [], assumed: [] } }) as unknown as LossReport['recovery'];
  const stopped = [loss({ verdict: 'io_stops', pgs_lose_availability: 3 })];
  expect(leftIn(report({ recovery: recovery(2) }))).toBe(4);
  expect(headline(report({ pools: stopped, recovery: recovery(0) })).text).toContain('which does not start by itself');
  expect(headline(report({ pools: stopped, recovery: recovery(6) })).text).not.toContain('by itself');
});

test('a choice is read from the address and what names nothing is left out', () => {
  const chosen = chosenOf({ buckets: 'hostA,,hostB', osds: '1,x,-2,3' });
  expect([...chosen.buckets]).toEqual(['hostA', 'hostB']);
  expect([...chosen.osds]).toEqual([1, 3]);
});

test('a result without harm is good only when everything it needs is known, and else says first what is not', () => {
  const gaps = (over: Partial<Gaps>): Gaps => ({ others: false, aged: false, ...over });
  expect(headline(report({}), undefined, gaps({}))).toMatchObject({ tone: 'success' });
  expect(headline(report({}), undefined, gaps({ others: true }))).toMatchObject({ tone: 'warning', title: 'What happens to other OSDs on these disks is not known' });
  expect(headline(report({}), undefined, gaps({ aged: true })).title).toMatch(/the data is old/);
  expect(headline(report({ pools: [loss({ reliability: 'unreliable' })] })).title).toMatch(/the prediction differs from the cluster/);
  expect(headline(report({ pools: [loss({ approximate: true })] })).title).toMatch(/an estimate/);
  expect(poolVerdict(loss(), 'permanent', undefined, gaps({ others: true }))).toEqual({ label: 'I/O continues (not all known)', role: 'info' });
  const stops = headline(report({ pools: [loss({ verdict: 'io_stops', pgs_lose_availability: 3 })] }), undefined, gaps({ others: true }));
  expect(stops.text).toMatch(/Whether data is lost too is not certain/);
});

test('placement groups that are down and may need a chosen OSD make a loss for good red', () => {
  const pool = loss({ verdict: 'uncertain', uncertain: 9, down_may_need: { pgs: 3, osds: [3, 61] } });
  expect(headline(report({ pools: [pool] }))).toMatchObject({ tone: 'error', title: 'Data may be lost: 3 placement groups are not active or miss objects, and may need osd.3, osd.61' });
  expect(headline(report({ pools: [loss({ verdict: 'uncertain', uncertain: 1, down_may_need: { pgs: 1, osds: [] } })] })).title).toBe('Data may be lost: 1 placement group is not active or misses objects, and may need an OSD on these disks that is not known');
  expect(poolVerdict(pool, 'permanent')).toEqual({ label: 'Data may be lost', role: 'error' });
  // The firmer case leads, and this one is still told.
  expect(headline(report({ pools: [{ ...pool, uncertain_all_lost: 2 }] }))).toMatchObject({ title: 'Data can be lost in 1 pool', text: expect.stringContaining('3 placement groups are not active or miss objects, and may need osd.3, osd.61') });
});
