import type { ConnectionV1, ConnectionsViewV1, CustomPageContextV1 } from '@omniviewdev/runtime/ui/pages/v1';
import * as runtime from '@omniviewdev/runtime/ui/v2';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, expect, test, vi } from 'vitest';

import { NO_CLUSTER } from '../data/connection';
import { NotOpen } from '../parts/NotOpen';
import { clustersPage } from './clusters';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), callAction: vi.fn(), runAction: vi.fn() }));

// jsdom has no modal dialog: the sheet is one, so the test gives it the two members the kit calls.
HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement) {
  this.removeAttribute('open');
};

const answer = (value: unknown) => runtime.jsonToValue(value as Parameters<typeof runtime.jsonToValue>[0]);
const MESSAGE = 'n1 (root@127.0.0.1:28022) offered the ssh-ed25519 host key SHA256:abc, which is not in /home/me/.config/omniview-ceph/known_hosts.';
const failures = {
  failures: [
    { connection: 'lab', code: 'FORBIDDEN', title: 'Host key not approved', message: MESSAGE, suggestions: ['Approve it on the Clusters page of the Ceph plugin: Check host key.'], class: 'host_key_unknown', node: 'n1', at: '2026-12-28T07:00:00Z' },
    { connection: 'old', code: 'PROVIDER_ERROR', title: 'Unsafe SSH file', message: '/home/me/.ssh/id is readable by others.', suggestions: ['Fix it with: chmod 600 /home/me/.ssh/id'], class: 'local_file', node: 'n1', at: '2026-12-28T07:00:00Z' },
  ],
};
const offered = { node: 'n1', hop: 'n1 (root@127.0.0.1:28022)', jump: false, address: '127.0.0.1:28022', algorithm: 'ssh-ed25519', fingerprint: 'SHA256:abc', knownHostsFile: '/home/me/known_hosts', knownHostsLine: 0, verify: 'ssh-keygen -lf /k.pub' };
const waiting = { configured: true, node: 'n1', nodes: ['n1'], state: 'host_key_unknown', sessions: 0, hostKey: offered };

const connection = (over: Partial<ConnectionV1>): ConnectionV1 => ({ key: 'lab', name: 'Lab', labels: { ssh: 'configured', ssh_user: 'root', source: 'Proxmox VE cluster file' }, state: 'forbidden', word: 'Access denied', role: 'error', reason: 'The operation is not permitted.', ...over });

const pageOf = (connections: readonly ConnectionV1[], verbs: { connect?: () => Promise<unknown>; open?: () => Promise<unknown> } = {}, settings?: { open: () => void }) => {
  const view: ConnectionsViewV1 = { loaded: true, failed: false, connections };
  const ok = () => Promise.resolve({ ok: true });
  const context = {
    plugin: 'ceph',
    route: { page: 'clusters', params: {} },
    connections: { subscribe: () => () => {}, getSnapshot: () => view, open: verbs.open ?? ok, connect: verbs.connect ?? ok, disconnect: ok, refresh: ok },
    ...(settings === undefined ? {} : { settings }),
  } as unknown as CustomPageContextV1;
  return <clustersPage.Body context={context} />;
};

beforeEach(() => {
  vi.mocked(runtime.callAction).mockReset().mockImplementation(({ request }) => Promise.resolve(answer(request.action === 'start-failures' ? failures : waiting)));
  vi.mocked(runtime.runAction).mockReset().mockResolvedValue({ status: 'ok', value: answer({ trusted: offered }) });
});

test('is the plugin’s start page, read in no connection', () => {
  expect(clustersPage).toMatchObject({ kind: 'custom', scope: 'plugin' });
});

test('says which cluster did not start and why, in the plugin’s words and not the window’s, with the host-key dialog one press away', async () => {
  render(pageOf([connection({}), connection({ key: 'ok', name: 'Fine', state: 'connected', word: 'Connected', role: 'healthy', reason: undefined })]));
  expect(await screen.findByText('Lab: Host key not approved')).toBeInTheDocument();
  expect(screen.getByText(new RegExp(`${MESSAGE.slice(0, 40).replace(/[()]/g, '\\$&')}.*Check host key\\.`))).toBeInTheDocument();
  expect(screen.queryByText('Fine: did not start')).not.toBeInTheDocument();
  fireEvent.click(screen.getAllByRole('button', { name: 'Check host key' })[0]!);
  expect(await screen.findByText('SHA256:abc')).toBeInTheDocument();
  expect(vi.mocked(runtime.callAction).mock.calls.map(([options]) => options.request.action)).toContain('ssh-state');
});

test('connects a cluster as soon as its key is approved', async () => {
  const connect = vi.fn(() => Promise.resolve({ ok: true }));
  render(pageOf([connection({})], { connect }));
  fireEvent.click((await screen.findAllByRole('button', { name: 'Check host key' }))[0]!);
  fireEvent.click(await screen.findByRole('button', { name: 'Trust this key' }));
  await waitFor(() => expect(connect).toHaveBeenCalledWith('lab'));
});

test('a failure that is no host key offers no host-key check in its reason, and says the fix', async () => {
  render(pageOf([connection({ key: 'old', name: 'Old' })]));
  expect(await screen.findByText('Old: Unsafe SSH file')).toBeInTheDocument();
  expect(screen.getByText(/chmod 600/)).toBeInTheDocument();
  // The card still offers the dialog; the reason itself does not, because no key is the cause.
  expect(screen.getAllByRole('button', { name: 'Check host key' })).toHaveLength(1);
});

test('says the window’s reason when the plugin has none of its own', async () => {
  vi.mocked(runtime.callAction).mockImplementation(() => Promise.resolve(answer({ failures: [] })));
  render(pageOf([connection({ key: 'x', name: 'X', reason: 'The source is unavailable.' })]));
  expect(await screen.findByText('X: did not start')).toBeInTheDocument();
  expect(screen.getAllByText('The source is unavailable.').length).toBeGreaterThan(0);
});

test('a cluster that started and then lost its connection is not said to have failed to start', async () => {
  vi.mocked(runtime.callAction).mockImplementation(() => Promise.resolve(answer({ failures: [], started: { x: '2026-12-29T01:09:00Z' } })));
  render(pageOf([connection({ key: 'x', name: 'X', state: 'unreachable', word: 'Not responding', reason: 'X does not answer since 01:44.' })]));
  expect(await screen.findByText('X: lost its connection')).toBeInTheDocument();
  expect(screen.getByText(/X does not answer since 01:44\. It started at .*The plugin tries again by itself\./)).toBeInTheDocument();
  expect(screen.queryByText('X: did not start')).not.toBeInTheDocument();
});

test('a failed Connect is not told beside the cluster once it is connected', async () => {
  vi.mocked(runtime.callAction).mockImplementation(() => Promise.resolve(answer({ failures: [] })));
  const connect = () => Promise.resolve({ ok: false, reason: 'The source is unavailable.' });
  const down = connection({ key: 'x', name: 'X', state: 'disconnected', word: 'Disconnected', role: 'stopped', reason: undefined });
  const { rerender } = render(pageOf([down], { connect }));
  fireEvent.click(await screen.findByRole('button', { name: 'Connect' }));
  expect(await screen.findByText("Couldn't connect X")).toBeInTheDocument();
  rerender(pageOf([{ ...down, state: 'connected', word: 'Connected', role: 'healthy' }], { connect }));
  await waitFor(() => expect(screen.queryByText("Couldn't connect X")).not.toBeInTheDocument());
});

test('with no cluster says where clusters come from, and opens the settings', async () => {
  const open = vi.fn();
  render(pageOf([], {}, { open }));
  expect(await screen.findByText('No Ceph cluster is configured')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Open settings' }));
  expect(open).toHaveBeenCalled();
});

test('a page of a connection that is not open says why on the Clusters page, without saying that it did not start', () => {
  const openPage = vi.fn();
  render(<NotOpen connection={{ connection: 'x', message: 'X does not answer since 01:44.', retry: () => {} }} openPage={openPage} />);
  expect(screen.queryByRole('button', { name: 'Why it did not start' })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Why it is not open' }));
  expect(openPage).toHaveBeenCalledWith({ page: 'clusters' });
});

test('a page of a connection opened with none says so and leads to the Clusters page, never a spinner', () => {
  const openPage = vi.fn();
  render(<NotOpen connection={{ connection: undefined, message: NO_CLUSTER, retry: () => {} }} openPage={openPage} />);
  expect(screen.getByText('No cluster is open')).toBeInTheDocument();
  expect(screen.getByText(NO_CLUSTER)).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Open the Clusters page' }));
  expect(openPage).toHaveBeenCalledWith({ page: 'clusters' });
});

test('a start that failed is told once, in the plugin’s words, also after Open', async () => {
  const open = vi.fn(() => Promise.resolve({ ok: false, reason: 'The source is unavailable.' }));
  render(pageOf([connection({ key: 'old', name: 'Old' }), connection({ key: 'up', name: 'Up', state: 'connected', word: 'Connected', role: 'healthy', reason: undefined })], { open }));
  expect(await screen.findByText('Old: Unsafe SSH file')).toBeInTheDocument();
  fireEvent.click(screen.getAllByRole('button', { name: 'Open' })[0]!);
  await waitFor(() => expect(open).toHaveBeenCalled());
  expect(screen.queryByText("Couldn't open Old")).not.toBeInTheDocument();
  // Without a reason of its own, the window's answer is all there is.
  fireEvent.click(screen.getAllByRole('button', { name: 'Open' })[1]!);
  expect(await screen.findByText("Couldn't open Up")).toBeInTheDocument();
});

test.each([[true, 'connected', /The cluster is connected\./], [false, 'failed', /The cluster did not start\. The page behind this dialog says why\./]])('after an approved key the dialog says how the connection went (%s)', async (ok, state, words) => {
  render(pageOf([connection({})], { connect: () => Promise.resolve({ ok, reason: 'x' }) }));
  fireEvent.click((await screen.findAllByRole('button', { name: 'Check host key' }))[0]!);
  const trust = await screen.findByRole('button', { name: 'Trust this key' });
  vi.mocked(runtime.callAction).mockImplementation(({ request }) => Promise.resolve(answer(request.action === 'start-failures' ? failures : { ...waiting, state, hostKey: undefined })));
  fireEvent.click(trust);
  expect(await screen.findByText(words)).toBeInTheDocument();
  expect(screen.queryByText(/Connect again/)).not.toBeInTheDocument();
  expect(screen.queryByText('Not connected')).not.toBeInTheDocument();
});
