import { LinkProvider } from '@omniviewdev/kit';
import { render, screen } from '@testing-library/react';
import { expect, test } from 'vitest';

import type { LossReport } from '../ceph';
import { loss } from '../model/testing';
import { Result } from './simulate';

const WHY = 'the bytes that move are estimated from the mean placement group of each pool';
const move = { pgs_short: 0, short_examples: [], pgs_move: 4, bytes_move: 1000, blocked_osds: [], blocked_more: false };
const report = (recovery: Partial<NonNullable<LossReport['recovery']>>): LossReport => ({
  mode: 'permanent', osds: 1, already_down: 0, verdict: 'survives', check: { reliability: 'verified', epoch: 1, compared: 32, differ: 0 },
  pools: [loss({ recovery: move }), loss({ pool: 2, name: 'still', recovery: { ...move, pgs_move: 0, bytes_move: 0 } })],
  recovery: { pgs_move: 4, pgs_short: 0, bytes_move: 1000, osds: [], truncated: false, nearfull: 0, backfillfull: 0, full: 0, approximate: false, notes: [], sizes_approximate: true, sizes_approximate_reason: WHY, mark_out: { in: 0, automatic: 0, reasons: [], assumed: [] }, ...recovery },
});
const show = (given: LossReport) => render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}><Result report={given} cluster={undefined} /></LinkProvider>);

test('estimated sizes are told at the sizes, and do not touch that every copy comes back', () => {
  show(report({}));
  expect(screen.getByText('Fully')).toBeInTheDocument();
  expect(screen.getByText('Nothing to rebuild')).toBeInTheDocument();
  expect(screen.queryByText('This part is approximate')).not.toBeInTheDocument();
  expect(screen.getByText('Data to move and fill are estimates')).toBeInTheDocument();
  expect(screen.getByText(/estimated from the mean placement group/)).toBeInTheDocument();
  expect(screen.getAllByText('~1000 B').length).toBeGreaterThan(0);
});

test('a recovery that is itself approximate still says so at each pool', () => {
  show(report({ approximate: true, notes: ['pool x is left out: refused'] }));
  expect(screen.getByText('Fully (approximate)')).toBeInTheDocument();
  expect(screen.getByText('This part is approximate')).toBeInTheDocument();
});

test('without anything that moves there is no estimate to tell', () => {
  show(report({ pgs_move: 0, bytes_move: 0, sizes_approximate: false, sizes_approximate_reason: undefined }));
  expect(screen.queryByText('Data to move and fill are estimates')).not.toBeInTheDocument();
  expect(screen.queryByText(/estimate/i)).not.toBeInTheDocument();
});
