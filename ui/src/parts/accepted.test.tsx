// @vitest-environment jsdom
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { expect, test, vi } from 'vitest';

import type { AcceptedRisk, NextAction } from '../ceph';
import { AcceptedRisks } from './AcceptedRisks';
import { AcceptSheet } from './AcceptSheet';
import { ActionList } from './ActionList';

HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement) {
  this.removeAttribute('open');
};

const action = (over: Partial<NextAction> = {}): NextAction => ({ id: 'HOST_SINGLE_POINT:r:h1', severity: 'warning', title: 'Pool a loses data if the disks of host h1 are lost', reason: 'copies on OSDs', evidence: [], commands: [], subjects: [], muted: false, truncated: false, ...over });
const offer = { scopes: [{ scope: 'risk', label: 'This risk', sentence: 'Pool a loses data with host h1.' }, { scope: 'rule', label: 'Rule r', sentence: 'Every pool of rule r may be lost with a host.' }] };
const accepted = (over: Partial<AcceptedRisk> = {}): AcceptedRisk => ({ key: 'rule:r:osd', at: '2026-12-29T12:00:00Z', sentence: 'The loss of a whole host for rule r.', hides: ['Pool a loses data'], new_pools: [], ...over });

test('only a risk of the design offers to be accepted, and one that came back says why', () => {
  const onAccept = vi.fn();
  render(<ActionList label="Next actions" onAccept={onAccept} actions={[action({ id: 'OSD_DOWN', severity: 'error', title: 'osd.1 is down' }), action({ accept: offer, back: { key: 'k', at: '2026-12-29T12:00:00Z', reason: 'pool b is new' } })]} />);
  expect(screen.getAllByRole('button', { name: 'Accept…' })).toHaveLength(1);
  expect(screen.getByText(/You accepted this.*It is shown again: .*pool b is new/i)).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Accept…' }));
  expect(onAccept).toHaveBeenCalledWith(expect.objectContaining({ id: 'HOST_SINGLE_POINT:r:h1' }));
});

test('the dialog says what is accepted for each scope, starts on Cancel, and stays open with the reason when it fails', async () => {
  const accept = vi.fn().mockResolvedValueOnce('The file cannot be written.').mockResolvedValueOnce(undefined);
  const onClose = vi.fn();
  render(<AcceptSheet action={action({ accept: offer })} accept={accept} onClose={onClose} />);
  expect(screen.getByText('Pool a loses data with host h1.')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Cancel' })).toHaveFocus();
  fireEvent.click(screen.getByRole('radio', { name: 'Rule r' }));
  expect(screen.getByText('Every pool of rule r may be lost with a host.')).toBeInTheDocument();
  fireEvent.change(screen.getByRole('textbox'), { target: { value: ' my choice ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Accept' }));
  await screen.findByText('The file cannot be written.');
  expect(onClose).not.toHaveBeenCalled();
  expect(accept).toHaveBeenCalledWith('rule', 'my choice');
  fireEvent.click(screen.getByRole('button', { name: 'Accept' }));
  await waitFor(() => expect(onClose).toHaveBeenCalledOnce());
});

test('accepted risks are one quiet line, with new pools told on it, and each can be taken back', async () => {
  const run = vi.fn().mockResolvedValue(undefined);
  render(<AcceptedRisks accepted={[accepted({ new_pools: ['b'], note: 'homelab' })]} problem={undefined} file="f" run={run} />);
  expect(screen.getByText('1 accepted risk')).toBeInTheDocument();
  expect(screen.getByText(/New since you accepted: 1 pool \(b\)/)).toBeInTheDocument();
  expect(screen.queryByText(/The loss of a whole host/)).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Show' }));
  expect(screen.getByText(/Note: homelab/)).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Stop accepting' }));
  expect(run).toHaveBeenCalledWith('stop', 'rule:r:osd');
  await waitFor(() => expect(screen.getByRole('button', { name: /Accept the new pools/ })).not.toHaveAttribute('aria-disabled', 'true'));
  fireEvent.click(screen.getByRole('button', { name: /Accept the new pools/ }));
  expect(run).toHaveBeenLastCalledWith('confirm', 'rule:r:osd');
});

test('a file that cannot be read says that it accepts nothing', () => {
  render(<AcceptedRisks accepted={[]} problem="Line 3 is not valid." file="~/x.yaml" run={vi.fn()} />);
  expect(screen.getByText(/Line 3 is not valid\. Nothing is accepted until it is fixed\. File: ~\/x\.yaml/)).toBeInTheDocument();
});
