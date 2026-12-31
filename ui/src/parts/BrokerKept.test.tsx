import * as runtime from '@omniviewdev/runtime/ui/v2';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';

import type { ShelfHost } from '../ceph';
import type { CephConnection } from '../data/connection';

import { BrokerKept } from './BrokerKept';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), callAction: vi.fn(), runAction: vi.fn() }));
vi.mock('../data/useRecords', () => ({ useRecords: () => ({ records: [{ record: { reference: { address: { id: 'fsid' } } } }] }) }));

const connection = { plugin: 'ceph', connection: 'lab', name: 'Lab', status: 'ready', message: undefined, retry: () => {} } as CephConnection;
const host = (name: string, over: Partial<ShelfHost> = {}): ShelfHost => ({ name, state: 'read', osds: [], shelves: [], drives: 0, behind: [], behind_unplaced: [], ...over });
const told = (value: unknown) => runtime.jsonToValue(value as Parameters<typeof runtime.jsonToValue>[0]);

const KEPT = { host: 'ceph1', state: 'kept', version: 'v0.4.0', size: 16100000, text: 'Broker kept on the node: v0.4.0, 16.1 MB', removable: true };
const NONE = { host: 'ceph2', state: 'none', text: 'Not kept on the node', removable: false };
const OTHER = { host: 'ceph3', state: 'foreign_version', text: 'Another version of the broker is on the node', removable: true };

beforeEach(() => {
  vi.mocked(runtime.callAction).mockReset();
  vi.mocked(runtime.runAction).mockReset();
});
afterEach(cleanup);

const open = () => fireEvent.click(screen.getByRole('button', { name: /Broker on the hosts/ }));

test('nothing asks a host until a person opens the section, and then once for each host', async () => {
  vi.mocked(runtime.callAction).mockImplementation(async ({ request }) => {
    const input = runtime.valueToJSON(request.input) as { host: string };
    return told({ ceph1: KEPT, ceph2: NONE, ceph3: OTHER }[input.host]);
  });
  render(<BrokerKept connection={connection} hosts={[host('ceph1'), host('ceph2'), host('ceph3'), host('ceph4', { state: 'no_ssh' })]} />);
  expect(runtime.callAction).not.toHaveBeenCalled();
  open();
  await waitFor(() => expect(screen.getByText('Broker kept on the node: v0.4.0, 16.1 MB')).toBeInTheDocument());
  expect(screen.getByText('Not kept on the node')).toBeInTheDocument();
  expect(screen.getByText('Another version of the broker is on the node')).toBeInTheDocument();
  expect(vi.mocked(runtime.callAction).mock.calls.map(([o]) => o.request.action)).toEqual(['broker-kept', 'broker-kept', 'broker-kept']);
  // A host that is not kept is offered no removal.
  expect(screen.getAllByRole('button', { name: 'Remove from the node' })).toHaveLength(2);
  // Closing and opening again asks nothing more; only Check again does.
  open();
  open();
  expect(runtime.callAction).toHaveBeenCalledTimes(3);
  fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
  await waitFor(() => expect(runtime.callAction).toHaveBeenCalledTimes(6));
});

test('the removal is asked of the host as its own run, without the sheet taking the confirmation, and shows the new state', async () => {
  vi.mocked(runtime.callAction).mockResolvedValue(told(KEPT));
  vi.mocked(runtime.runAction).mockResolvedValue({ status: 'ok', value: told({ host: 'ceph1', state: 'none', text: 'Not kept on the node', removable: false }) });
  render(<BrokerKept connection={connection} hosts={[host('ceph1')]} />);
  open();
  fireEvent.click(await screen.findByRole('button', { name: 'Remove from the node' }));
  await waitFor(() => expect(screen.getByText('Not kept on the node')).toBeInTheDocument());
  const options = vi.mocked(runtime.runAction).mock.calls[0]![0];
  expect(options.request.action).toBe('broker-remove');
  expect(runtime.valueToJSON(options.request.input)).toEqual({ host: 'ceph1' });
  expect(options).not.toHaveProperty('reviewed');
  expect(screen.queryByRole('button', { name: 'Remove from the node' })).toBeNull();
});

test('a person who declines the confirmation changes nothing, and a failure is told as the host worded it', async () => {
  vi.mocked(runtime.callAction).mockResolvedValue(told(OTHER));
  vi.mocked(runtime.runAction).mockResolvedValueOnce({ status: 'denied' }).mockResolvedValueOnce({ status: 'error', code: 'X', message: 'The directory that the broker is kept in is not private to the SSH account.' });
  render(<BrokerKept connection={connection} hosts={[host('ceph3')]} />);
  open();
  const remove = await screen.findByRole('button', { name: 'Remove from the node' });
  fireEvent.click(remove);
  await waitFor(() => expect(runtime.runAction).toHaveBeenCalledTimes(1));
  expect(screen.queryByText(/not private/)).toBeNull();
  fireEvent.click(await screen.findByRole('button', { name: 'Remove from the node' }));
  await waitFor(() => expect(screen.getByText(/not private to the SSH account/)).toBeInTheDocument());
  expect(screen.getByText('Another version of the broker is on the node')).toBeInTheDocument();
});

test('a host that cannot be asked says why, and the others are shown', async () => {
  vi.mocked(runtime.callAction).mockImplementation(async ({ request }) => {
    if ((runtime.valueToJSON(request.input) as { host: string }).host === 'ceph1') throw new Error('x');
    return told(NONE);
  });
  render(<BrokerKept connection={connection} hosts={[host('ceph1'), host('ceph2')]} />);
  open();
  await waitFor(() => expect(screen.getByText('Not kept on the node')).toBeInTheDocument());
  expect(screen.getAllByRole('listitem')).toHaveLength(2);
});

test('a copy that stays after a removal is said so in the words of both plugins, with no Remove button, and the page is told', async () => {
  const stays = { host: 'ceph1', state: 'kept', version: 'v0.4.0', size: 16100000, text: 'This plugin no longer uses the copy on the node. It stays, because another program or computer uses it.', removable: false, used_by_others: true };
  vi.mocked(runtime.callAction).mockResolvedValue(told(KEPT));
  vi.mocked(runtime.runAction).mockResolvedValue({ status: 'ok', value: told(stays) });
  const changed = vi.fn();
  render(<BrokerKept connection={connection} hosts={[host('ceph1')]} onChanged={changed} />);
  open();
  fireEvent.click(await screen.findByRole('button', { name: 'Remove from the node' }));
  await waitFor(() => expect(screen.getByText(stays.text)).toBeInTheDocument());
  expect(screen.queryByText(/Broker kept on the node/)).toBeNull();
  expect(screen.queryByRole('button', { name: 'Remove from the node' })).toBeNull();
  expect(changed).toHaveBeenCalledTimes(1);
});
