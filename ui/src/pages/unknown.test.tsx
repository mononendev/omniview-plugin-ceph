import { LinkProvider } from '@omniviewdev/kit';
import { render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { expect, test } from 'vitest';

import { partWords, type ClusterBody, type LossReport, type OSDExplanation, type PartBody, type Survival } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { troubleOf } from '../model/freshness';
import { membersState } from '../model/crush';
import { headline, recoversTold } from '../model/loss';
import { poolUnknown } from '../model/protection';
import { level, loss, osd, pool, survival } from '../model/testing';
import { stillTold } from './overview';
import { OSDExplain, verdictOf } from '../parts/OSDExplain';
import { PoolProtection } from '../parts/PoolProtection';

const PARTS = ['status', 'health', 'osdmap', 'pgs', 'usage', 'pool_usage', 'metadata', 'config', 'devices', 'crashes', 'balancer'];
const ratios = { nearfull: 0.85, backfillfull: 0.9, full: 0.95 };
/** A cluster of which every part is read, but those that are given. */
const cluster = (...parts: readonly PartBody[]): ClusterBody => ({
  fsid: 'f', release: { major: 19, name: 'squid', mixed: false }, connection: { state: 'ok' }, manager: { state: 'ok' }, flags: [], ratios, counts: {},
  parts: PARTS.map((name) => parts.find((given) => given.part === name) ?? { part: name, state: 'ok', commands: [] }),
});
const denied = (name: string): PartBody => ({ part: name, state: 'denied', commands: [name] });
const data = (parts: readonly string[], stale = false) => ({ at: '2026-12-27T12:00:00Z', oldest_at: '2026-12-27T12:00:00Z', connection: { state: 'ok' as const }, stale, parts });
const ready = <T,>(value: T): Answer<T> => ({ data: value, state: 'ready', code: undefined, message: undefined, retry: () => {} });
const show = (page: ReactNode) => render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}>{page}</LinkProvider>);

const explained = (over: Partial<OSDExplanation> = {}): OSDExplanation => ({
  data: data(PARTS.filter((name) => name !== 'pool_usage' && name !== 'balancer')), osd: osd(5), location: [], state: 'up, in', why: [], findings: [], pools: [], problems: [], actions: [], devices: [], config: { state: 'ok', options: [], truncated: false }, ...over,
});

test('an OSD of which the use was not read is not told as well or as not near full', () => {
  const { osd: body } = explained();
  const bare = { ...body, utilization: undefined } as unknown as OSDExplanation['osd'];
  show(<OSDExplain name="osd.5" answer={ready(explained({ osd: bare, data: data(PARTS, true) }))} cluster={cluster(denied('usage'))} />);
  expect(screen.queryByText('Well')).not.toBeInTheDocument();
  expect(screen.queryByText(/not near full/)).not.toBeInTheDocument();
  expect(screen.getByText(/Not known: how full it is/)).toBeInTheDocument();
});

test('an OSD is well only when everything that this rests on was read', () => {
  show(<OSDExplain name="osd.5" answer={ready(explained())} cluster={cluster()} />);
  expect(screen.getByText('Well')).toBeInTheDocument();
  expect(screen.getByText(/It is up and in, not near full/)).toBeInTheDocument();
});

test('a pool of which the use was not read is not told as well', () => {
  const held = survival([level('osd'), level('host')], { size: 3, min_size: 2 });
  const answer: Survival = { data: data(['osdmap', 'pgs']), check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools: [held] };
  const rule = { id: 0, name: 'r', type: 'replicated', steps: [] };
  show(<PoolProtection pool={pool()} rule={rule} survival={held} answer={ready(answer)} cluster={cluster(denied('pool_usage'))} warnings={[]} />);
  expect(screen.queryByText('Well')).not.toBeInTheDocument();
  expect(screen.getByText(/Not known: how full it is/)).toBeInTheDocument();
});

test('a loss that is not computed for every pool does not say that no data is lost', () => {
  const report = (pools: LossReport['pools']): LossReport => ({ mode: 'permanent', osds: 1, already_down: 0, check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools }) as LossReport;
  const stops = loss({ verdict: 'io_stops', pgs_lose_availability: 3 });
  expect(headline(report([stops])).text).toContain('No data is lost');
  expect(headline(report([stops, loss({ name: 'x', error: 'refused', verdict: 'uncertain' })])).text).not.toContain('No data is lost');
  expect(headline(report([stops, loss({ name: 'x', reliability: 'unverified' })])).text).not.toContain('No data is lost');
  expect(headline(report([])).title).toBe('There is no pool to compute');
});

test('a status that does not come in time does not claim that the quorum is lost', () => {
  const since = '2026-12-27T11:00:00Z';
  const silent = { ...cluster({ part: 'osdmap', state: 'stale', cause: 'no_answer', data_at: since, commands: [] }), connection: { state: 'no_answer', since } } as unknown as ClusterBody;
  expect(troubleOf(silent)).toMatchObject({ kind: 'no_answer', since, partly: false, title: 'The cluster does not answer in time' });
  expect(troubleOf(silent)!.text).toMatch(/may have no quorum.*or the link/);
  expect(partWords(silent.parts.find((part) => part.part === 'osdmap')!)).toContain('did not come in time');
  const said = troubleOf({ ...silent, connection: { state: 'no_quorum', since } })!;
  expect(said.text).toContain('Ceph says');
  expect(said.text).not.toContain('too slow');
});

test('what was found of an OSD stays, with what is not known beside it', () => {
  const found = verdictOf(explained({ why: [{ code: 'out', text: 'osd.5 is out', evidence: [] }] }), cluster(denied('crashes'), denied('health')));
  expect(found.map((item) => item.state.label)).toEqual(['Out', 'Not known']);
  expect(found[1]!.text).toBe('Not known: whether a health check names it, whether it crashed.');
  // A part that is only being renewed is not missing.
  expect(verdictOf(explained(), cluster({ part: 'usage', state: 'stale', cause: 'changed', commands: [] }))[0]!.state.label).toBe('Well');
});

test('nothing is told as still when Ceph does not report the placement groups, or not all of them are good', () => {
  const recovery = { rates: {}, events: [] };
  const states = (...given: ReadonlyArray<readonly [string, number]>) => given.map(([state, count]) => ({ state, count }));
  const told = (over: Partial<ClusterBody>) => stillTold({ ...cluster(), recovery, ...over }, undefined);
  expect(told({ pg_states: states(['active+clean', 32]), counts: { pools: 1 } })).toEqual({ label: 'No data is moving and nothing is missing', role: 'healthy' });
  expect(told({ pg_states: [], counts: { pools: 1 } })).toMatchObject({ role: 'info', label: expect.stringContaining('Not known') });
  expect(told({ counts: {} })!.role).toBe('info');
  expect(told({ pg_states: [], counts: { pools: 0 } })!.label).toContain('no pool');
  expect(told({ pg_states: states(['active+clean', 31], ['down', 1]), counts: { pools: 1 } })).toBeUndefined();
});

test('a recovery is told as full only when it is known that there is room', () => {
  const recovery = { pgs_short: 0, short_examples: [], pgs_move: 4, bytes_move: 1000, blocked_osds: [], blocked_more: false };
  expect(recoversTold(loss({ recovery }), false, undefined)).toEqual({ label: 'Fully', role: 'healthy' });
  expect(recoversTold(loss({ recovery }), false, 'no OSD usage (denied)').role).toBe('info');
  const { bytes_move: _, ...unmeasured } = recovery;
  expect(recoversTold(loss({ recovery: unmeasured }), false, undefined).role).toBe('info');
  expect(recoversTold(loss({ recovery: { ...unmeasured, pgs_move: 0 } }), false, 'x').label).toBe('Nothing to rebuild');
  expect(recoversTold(loss(), false, undefined).label).toBe('Not computed');
});

test('a bucket is all up only with OSDs that the OSD map has', () => {
  expect(membersState([osd(1), osd(2)])).toEqual({ label: 'all up', role: 'healthy' });
  expect(membersState([])).toEqual({ label: 'no OSD', role: 'stopped' });
  expect(membersState([osd(1), osd(2, { exists: false, up: false, in: false })]).label).toBe('1 not in the OSD map');
  expect(membersState([osd(1), osd(2, { up: false })]).role).toBe('error');
});

test('a pool names each thing that was not read', () => {
  const rule = { id: 0, name: 'r', type: 'replicated', steps: [] };
  const good = survival([level('osd')]);
  expect(poolUnknown(pool({ percent_used: 0.1 }), good, rule, ratios)).toEqual([]);
  expect(poolUnknown(pool(), undefined, undefined, ratios)).toEqual(['what it survives', 'what its rule asks for', 'how full it is']);
  expect(poolUnknown(pool({ percent_used: 0.1 }), survival([], { error: 'refused' }), rule, ratios)).toEqual(['what it survives']);
});
