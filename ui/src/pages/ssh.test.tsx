import type { ConnectionsViewV1, CustomPageContextV1 } from '@omniviewdev/runtime/ui/pages/v1';
import * as runtime from '@omniviewdev/runtime/ui/v2';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, expect, test, vi } from 'vitest';

import type { ClusterTransport } from '../ceph';
import { NotOpen } from '../parts/NotOpen';
import { nodeFact, SSHCard } from '../parts/SSHCard';
import { sshPage } from './ssh';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), callAction: vi.fn(), runAction: vi.fn() }));

// jsdom has no modal dialog: the sheet is one, so the test gives it the two members the kit calls.
HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement) {
  this.removeAttribute('open');
};

const REFUSED = 'ceph1 (root@192.0.2.11:22) offered the ssh-ed25519 host key SHA256:abc, which is not in /home/me/known_hosts.';
const offered = { node: 'ceph1', hop: 'ceph1 (root@192.0.2.11:22)', jump: false, address: '192.0.2.11:22', algorithm: 'ssh-ed25519', fingerprint: 'SHA256:abc', knownHostsFile: '/home/me/known_hosts', knownHostsLine: 0, verify: 'ssh-keygen -lf /k.pub' };
const waiting = { configured: true, node: 'ceph1', nodes: ['ceph1'], state: 'host_key_unknown', sessions: 0, hostKey: offered };
const answer = (value: unknown) => runtime.jsonToValue(value as Parameters<typeof runtime.jsonToValue>[0]);

const pageOf = (open: () => Promise<unknown>, id = 'lab') => {
  const view = { loaded: true, failed: false, connections: [{ key: 'lab', name: 'Lab', labels: {}, state: 'forbidden', word: 'Access denied', role: 'error', reason: REFUSED }] } as unknown as ConnectionsViewV1;
  const context = { route: { page: 'ssh', params: { id } }, connections: { subscribe: () => () => {}, getSnapshot: () => view, open } } as unknown as CustomPageContextV1;
  return <sshPage.Body context={context} />;
};

beforeEach(() => {
  vi.mocked(runtime.callAction).mockReset().mockResolvedValue(answer(waiting));
  vi.mocked(runtime.runAction).mockReset().mockResolvedValue({ status: 'ok', value: answer({ trusted: offered }) });
});

test('the page may send actions without a connection, and says which connection it is about', () => {
  expect(sshPage).toMatchObject({ scope: 'plugin', subject: 'id' });
});

test('from the refused key to the open connection: the reason, the key, the approval, and only then a connect', async () => {
  const open = vi.fn().mockResolvedValue({ ok: true });
  render(pageOf(open));
  expect(screen.getByText(REFUSED)).toBeInTheDocument();
  fireEvent.click(await screen.findByRole('button', { name: 'Trust this key' }));
  expect(await screen.findByText('The host key is approved')).toBeInTheDocument();
  expect(screen.queryByText(REFUSED)).not.toBeInTheDocument();
  expect(open).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText('Connect and open the Overview'));
  await waitFor(() => expect(open).toHaveBeenCalledWith('lab'));
});

test('a connect that fails again says why, and no longer that all is well', async () => {
  render(pageOf(vi.fn().mockResolvedValue({ ok: false, reason: 'ceph2 offered another key.' })));
  fireEvent.click(await screen.findByRole('button', { name: 'Trust this key' }));
  await screen.findByText('The host key is approved');
  fireEvent.click(screen.getByText('Connect and open the Overview'));
  expect(await screen.findByText('ceph2 offered another key.')).toBeInTheDocument();
  expect(screen.queryByText('The host key is approved')).not.toBeInTheDocument();
});

test('a connection that is gone reads nothing over SSH', () => {
  render(pageOf(vi.fn(), 'other'));
  expect(screen.getByText('This connection does not exist')).toBeInTheDocument();
  expect(runtime.callAction).not.toHaveBeenCalled();
});

test('a connection refused for its host key leads to the key; any other failure to a retry, with the SSH access beside it', () => {
  const openPage = vi.fn();
  const retry = vi.fn();
  const { rerender } = render(<NotOpen connection={{ connection: 'lab', message: REFUSED, retry }} openPage={openPage} />);
  expect(screen.getByText(REFUSED)).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'SSH host key' }));
  expect(openPage).toHaveBeenCalledWith({ page: 'ssh', params: { id: 'lab' } });
  rerender(<NotOpen connection={{ connection: 'lab', message: 'The connection timed out.', retry }} openPage={openPage} />);
  expect(screen.getByText('This connection is not open')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(retry).toHaveBeenCalledOnce();
  expect(screen.getByRole('button', { name: 'SSH host key' })).toBeInTheDocument();
});

test('a Rook cluster names its toolbox pod and offers no SSH host key', () => {
  const toolbox: ClusterTransport = { via: 'kubernetes', node: 'rook-ceph-tools-5f7d8-a', state: 'lost', since: '2026-12-27T12:00:00Z', failure: { class: 'unreachable', title: 'Kubernetes API not reachable', message: 'The API server did not answer.' } };
  expect(nodeFact(toolbox)).toBe('Toolbox pod: rook-ceph-tools-5f7d8-a, connection lost');
  render(<SSHCard transport={toolbox} onOpen={vi.fn()} />);
  expect(screen.getByText('Rook toolbox')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'SSH host key' })).toBeNull();
  expect(screen.queryByText('Failover')).toBeNull();
  expect(screen.getByText('rook-ceph-tools-5f7d8-a: Kubernetes API not reachable')).toBeInTheDocument();
  expect(screen.queryByText('The certificate of the API server is not checked')).toBeNull();
});

test('a kubeconfig that does not check the certificate is a warning on the card', () => {
  render(<SSHCard transport={{ via: 'kubernetes', node: 'rook-ceph-tools-5f7d8-a', state: 'connected', since: '2026-12-27T12:00:00Z', insecure_tls: true }} onOpen={undefined} />);
  expect(screen.getByText('The certificate of the API server is not checked')).toBeInTheDocument();
});

test('the Overview says the node in use, the order of the nodes, and why one was left', () => {
  const base: ClusterTransport = { node: 'ceph2', state: 'connected', since: '2026-12-27T12:00:00Z', nodes: ['ceph1', 'ceph2', 'ceph3'], passed: [{ node: 'ceph1', title: 'Node not reachable', message: 'connection refused' }] };
  expect(nodeFact(base)).toBe('SSH: ceph2 after a failover');
  expect(nodeFact({ ...base, passed: [] })).toBe('SSH: ceph2');
  expect(nodeFact({ ...base, state: 'lost' })).toBe('SSH: ceph2, connection lost');
  const { rerender } = render(<SSHCard transport={base} onOpen={vi.fn()} />);
  expect(screen.getByText('ceph1, then ceph2 (in use), then ceph3')).toBeInTheDocument();
  expect(screen.getByText('ceph1 was left:')).toBeInTheDocument();
  expect(screen.getByText('Connected')).toBeInTheDocument();
  rerender(<SSHCard transport={{ node: 'ceph1', state: 'failed', since: base.since, nodes: ['ceph1'], failure: { class: 'host_key_changed', title: 'Host key changed', message: 'It differs from line 3.' } }} onOpen={vi.fn()} />);
  expect(screen.getByText('ceph1: Host key changed')).toBeInTheDocument();
  expect(screen.queryByText('Connected')).not.toBeInTheDocument();
  expect(screen.getByText('None: this connection has only one node')).toBeInTheDocument();
});
