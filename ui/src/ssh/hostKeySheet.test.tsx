import * as runtime from '@omniviewdev/runtime/ui/v2';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { HostKeySheet } from './hostKeySheet';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), callAction: vi.fn(), runAction: vi.fn() }));

const FINGERPRINT = 'SHA256:2p0kV7m1sS3zXv5mPzR0bYQnLq2c9w4h8Jk6dTfXyEo';
const endpoint = { host: '192.0.2.11', port: 22, user: 'root', source: 'hosts', detail: 'the hosts list of the cluster in clusters.yaml', note: '', jumps: [] };
const offered = {
  node: 'ceph1',
  hop: 'ceph1 (root@192.0.2.11:22)',
  jump: false,
  host: '192.0.2.11',
  address: '192.0.2.11:22',
  algorithm: 'ssh-ed25519',
  fingerprint: FINGERPRINT,
  knownHostsFile: '/home/me/.config/omniview-ceph/known_hosts',
  knownHostsLine: 0,
  verify: 'ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub',
};
const idle = { configured: true, node: 'ceph1', nodes: ['ceph1', 'ceph2'], state: 'idle', sessions: 0, endpoint };
const unknown = { ...idle, state: 'host_key_unknown', hostKey: offered, failure: { class: 'host_key_unknown', title: 'Host key not approved', message: 'm', suggestion: 's', hostKey: offered } };

// jsdom has no modal dialog: the sheet is one, so the test gives it the two members the kit calls.
HTMLDialogElement.prototype.showModal = function showModal(this: HTMLDialogElement) {
  this.setAttribute('open', '');
};
HTMLDialogElement.prototype.close = function close(this: HTMLDialogElement) {
  this.removeAttribute('open');
};

const answer = (value: unknown) => runtime.jsonToValue(value as Parameters<typeof runtime.jsonToValue>[0]);
const calledActions = () => vi.mocked(runtime.callAction).mock.calls.map(([options]) => options.request.action);

beforeEach(() => {
  vi.mocked(runtime.callAction).mockReset();
  vi.mocked(runtime.runAction).mockReset();
});

describe('the SSH host key dialog', () => {
  it('reads the state without connecting, shows where the address came from, and checks the key only when asked', async () => {
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(idle)).mockResolvedValueOnce(answer(unknown));
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    expect(await screen.findByText('root@192.0.2.11:22')).toBeInTheDocument();
    expect(screen.getByText(endpoint.detail)).toBeInTheDocument();
    expect(calledActions()).toEqual(['ssh-state']);
    fireEvent.click(screen.getByRole('button', { name: 'Check host key' }));
    expect(await screen.findByText(FINGERPRINT)).toBeInTheDocument();
    expect(calledActions()).toEqual(['ssh-state', 'ssh-check-host-key']);
    expect(screen.getByText(/run ssh-keygen -lf \/etc\/ssh\/ssh_host_ed25519_key\.pub and approve only if it prints/)).toBeInTheDocument();
  });

  it('trusts exactly the fingerprint shown, through the host’s run lane, which asks the person', async () => {
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(unknown));
    vi.mocked(runtime.runAction).mockResolvedValue({ status: 'ok', value: answer({ trusted: offered }) });
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Trust this key' }));
    expect(await screen.findByText(/was added to \/home\/me\/\.config\/omniview-ceph\/known_hosts/)).toBeInTheDocument();
    const request = vi.mocked(runtime.runAction).mock.calls[0]![0].request;
    expect(request.action).toBe('ssh-trust-host-key');
    expect(runtime.valueToJSON(request.input)).toEqual({ connection: 'lab', node: 'ceph1', fingerprint: FINGERPRINT });
    expect(request.route.connection).toBe('');
  });

  it('puts the focus on Cancel, never on Trust, when a key waits for approval', async () => {
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(unknown));
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    await screen.findByRole('button', { name: 'Trust this key' });
    await waitFor(() => expect(screen.getByRole('button', { name: 'Cancel' })).toHaveFocus());
  });

  it('moves the focus to Cancel when Check host key finds a key, so that Enter does not approve it', async () => {
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(idle)).mockResolvedValueOnce(answer(unknown));
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    const check = await screen.findByRole('button', { name: 'Check host key' });
    check.focus();
    fireEvent.click(check);
    await screen.findByRole('button', { name: 'Trust this key' });
    await waitFor(() => expect(screen.getByRole('button', { name: 'Cancel' })).toHaveFocus());
    expect(screen.getByRole('button', { name: 'Trust this key' })).not.toHaveFocus();
  });

  it('keeps the key on screen and says nothing when the person declines', async () => {
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(unknown));
    vi.mocked(runtime.runAction).mockResolvedValue({ status: 'denied' });
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Trust this key' }));
    await waitFor(() => expect(runtime.runAction).toHaveBeenCalledOnce());
    expect(screen.getByRole('button', { name: 'Trust this key' })).toBeInTheDocument();
    expect(screen.queryByText(/was added to/)).not.toBeInTheDocument();
  });

  it('shows a changed key with the file and line, and offers no approval', async () => {
    const changed = {
      ...idle,
      state: 'failed',
      failure: {
        class: 'host_key_changed',
        title: 'Host key changed',
        message: 'ceph1 offered a host key that differs from the key recorded in /k line 3.',
        suggestion: 'The plugin never accepts a changed key.',
        hostKey: { ...offered, knownHostsFile: '/k', knownHostsLine: 3 },
      },
    };
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer(changed));
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    expect(await screen.findByText('Host key changed')).toBeInTheDocument();
    expect(screen.getByText('/k, line 3')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Trust this key' })).not.toBeInTheDocument();
  });

  it('sends the person to the jump host itself to compare a jump host’s key', async () => {
    const jumpKey = { ...offered, hop: 'jump host root@192.0.2.1:22', jump: true };
    vi.mocked(runtime.callAction).mockResolvedValueOnce(answer({ ...unknown, hostKey: jumpKey }));
    render(<HostKeySheet connection="lab" name="Lab" onClose={vi.fn()} />);
    expect(await screen.findByText(/^On a local login on the jump host root@192\.0\.2\.1:22, run ssh-keygen/)).toBeInTheDocument();
    expect(screen.queryByText(/the node's own console or a local login on it/)).not.toBeInTheDocument();
  });
});
