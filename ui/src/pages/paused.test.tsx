import { LinkProvider } from '@omniviewdev/kit';
import { render, screen } from '@testing-library/react';
import { expect, test } from 'vitest';

import type { ClusterBody, LossReport, Survival } from '../ceph';
import { headline, poolVerdict } from '../model/loss';
import { lossWords, poolWarnings, protectionNow } from '../model/protection';
import { stoppedOf, stoppedText, UNPAUSE } from '../model/stopped';
import { level, loss, pool, survival } from '../model/testing';
import { Paused } from '../parts/Banner';
import { healthState } from './overview';
import { PoolProtection } from '../parts/PoolProtection';

const paused = (...flags: readonly string[]): ClusterBody => ({ fsid: 'f', release: { major: 19, name: 'squid', mixed: false }, connection: { state: 'ok' }, flags, counts: {}, parts: ['status', 'osdmap', 'pgs', 'usage', 'pool_usage'].map((part) => ({ part, state: 'ok', commands: [] })) });

test('the page of a pool says at its top that I/O is stopped, by what, and what ends it, and no level says that I/O continues', () => {
  const held = survival([level('osd'), level('host')], { size: 3, min_size: 2 });
  const data: Survival = { check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools: [held], io_stopped: 'no pool serves I/O now: the pauserd and pausewr flags stop every client read and write' };
  render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}><PoolProtection pool={pool()} rule={undefined} survival={held} answer={{ data, state: 'ready', code: undefined, message: undefined, retry: () => {} }} cluster={paused('noout', 'pauserd', 'pausewr')} warnings={[]} /></LinkProvider>);
  expect(screen.queryByText(/I\/O continues/)).not.toBeInTheDocument();
  expect(screen.getByText('Client reads and writes are stopped')).toBeInTheDocument();
  expect(screen.getByText(/pauserd and pausewr/)).toBeInTheDocument();
  expect(screen.getByText('ceph osd unset pause')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: /unset(?! pause$)|resume|end/i })).not.toBeInTheDocument();
});

test('each pause says what it stops and by which flag, from the record or from the answer', () => {
  expect(stoppedOf(['noout'])).toBeUndefined();
  expect(stoppedOf([], undefined)).toBeUndefined();
  expect(stoppedOf(['pauserd'])!.title).toBe('Client reads are stopped');
  expect(stoppedOf(['pausewr'])!.title).toBe('Client writes are stopped');
  expect(stoppedOf(['pauserd', 'pausewr'])!.title).toBe('Client reads and writes are stopped');
  expect(stoppedOf([], 'no pool serves writes now: the pausewr flag stops every client write')).toEqual(stoppedOf(['pausewr']));
  // An answer with other words still says that something is stopped.
  expect(stoppedOf([], 'something')!.now).toBe('I/O is stopped now');
  expect(UNPAUSE).toBe('ceph osd unset pause');
});

test('the notice is there only for a pause, and says when it comes from old data', () => {
  const { container, rerender } = render(<Paused cluster={paused('noout')} />);
  expect(container).toBeEmptyDOMElement();
  rerender(<Paused cluster={paused('pausewr')} />);
  expect(screen.getByText('Client writes are stopped')).toBeInTheDocument();
  expect(screen.getByText('ceph osd unset pause')).toBeInTheDocument();
  const lost: ClusterBody = { ...paused('pausewr'), parts: [{ part: 'osdmap', state: 'stale', cause: 'connection_lost', commands: [] }] };
  expect(stoppedText(stoppedOf(['pausewr'])!, lost)).toContain('by old data');
  expect(stoppedText(stoppedOf(['pausewr'])!, paused())).not.toContain('old data');
});

test('no result says that I/O continues, or is good, while it is stopped', () => {
  const all = stoppedOf(['pauserd', 'pausewr']);
  const report = (over: Partial<LossReport>): LossReport => ({ mode: 'outage', osds: 1, already_down: 0, check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools: [loss()], ...over }) as LossReport;
  const refused = loss({ name: 'x', error: 'refused', verdict: 'uncertain' });
  for (const pools of [[loss()], [loss(), refused], [loss({ verdict: 'io_stops', pgs_lose_availability: 3 })], [loss({ verdict: 'uncertain', uncertain: 32 })], [loss({ reliability: 'unverified' })]]) {
    const told = headline(report({ pools }), all);
    expect(told).toMatchObject({ tone: 'warning', title: 'I/O is stopped now, with or without this failure' });
    expect(told.text).not.toMatch(/I\/O continues/);
  }
  expect(headline(report({ pools: [loss(), refused] }), all).text).toContain('1 pool could not be computed: x');
  // The loss of data is worse than a pause and stays the headline.
  const data = headline(report({ mode: 'permanent', pools: [loss({ verdict: 'data_lost', pgs_lose_data: 2 })] }), all);
  expect(data).toMatchObject({ tone: 'error', title: 'Data is lost in 1 pool' });
  expect(data.text).toContain('I/O is stopped now in every pool');
  for (const verdict of ['survives', 'io_stops', 'uncertain'] as const) {
    for (const mode of ['outage', 'permanent'] as const) {
      const told = poolVerdict(loss({ verdict, uncertain_all_lost: verdict === 'uncertain' ? 1 : 0 }), mode, all);
      expect(told.label).not.toMatch(/I\/O (continues|stops|can stop)/);
      expect(told.role).not.toBe('healthy');
    }
    expect(lossWords(level('host', { verdict }), 'verified', all).label).not.toMatch(/I\/O (continues|stops)/);
  }
  expect(poolVerdict(loss(), 'outage', stoppedOf(['pausewr'])).label).toBe('No change, writes are stopped now');
  expect(poolVerdict(loss(), 'outage')).toEqual({ label: 'I/O continues', role: 'healthy' });
});

test('a pool is not told as surviving, and a muted check of Ceph does not make the cluster healthy', () => {
  const all = stoppedOf(['pauserd', 'pausewr']);
  const good = survival([level('osd'), level('host')]);
  expect(protectionNow(good, all)).toEqual({ label: 'I/O is stopped now', role: 'error', tip: 'The flags pauserd and pausewr are set. When that is ended: survives 1 host.' });
  expect(protectionNow(good, undefined).label).toBe('Survives 1 host');
  expect(poolWarnings(pool(), good, undefined, undefined, all)[0]!.code).toBe('paused');
  expect(healthState({ ...paused('pauserd', 'pausewr'), health: { status: 'HEALTH_OK', checks: [] } })).toEqual({ label: 'I/O is stopped now', role: 'error' });
  expect(healthState({ ...paused(), health: { status: 'HEALTH_OK', checks: [] } }).label).toBe('Healthy');
});

test('the protection of a pool says where to see which disks share a shelf, and not that the plugin cannot know it', () => {
  const held = survival([level('osd'), level('host')], { size: 3, min_size: 2 });
  const data: Survival = { check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 }, pools: [held] };
  render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}><PoolProtection pool={pool()} rule={undefined} survival={held} answer={{ data, state: 'ready', code: undefined, message: undefined, retry: () => {} }} cluster={paused()} warnings={[]} /></LinkProvider>);
  expect(screen.queryByText(/The plugin does not know which disks share a shelf/)).not.toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'Shelves' })).toBeInTheDocument();
});
