import * as runtime from '@omniviewdev/runtime/ui/v2';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, expect, test, vi } from 'vitest';

import type { ClusterBody } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useAnswer } from '../data/useAnswer';
import { ChangesCard, osdIDs, resultOf } from './ChangesCard';

vi.mock('@omniviewdev/runtime/ui/v2', async (load) => ({ ...(await load<typeof runtime>()), callAction: vi.fn(), runAction: vi.fn() }));
vi.mock('../data/useAnswer', () => ({ useAnswer: vi.fn() }));

const connection: CephConnection = { plugin: 'ceph', connection: 'lab', name: 'Lab', status: 'ready', message: undefined, retry: () => {} };
const reference: runtime.ResourceReference = { address: { provider: 'ceph', authority: 'a', type: 'ceph::v1::Cluster', scope: [], id: 'fsid' }, incarnation: 'fsid' } as runtime.ResourceReference;
const clusterWith = (changes: boolean | undefined): ClusterBody => ({ fsid: 'fsid', flags: ['noout'], parts: [], counts: {}, connection: { state: 'ok' }, release: { major: 20, name: 'tentacle', mixed: false }, ...(changes === undefined ? {} : { changes }) }) as unknown as ClusterBody;
const idle = { data: undefined, state: 'idle', code: undefined, message: undefined, retry: () => {} } as const;

/** The text is drawn: not only in a notice's hidden description, which a screen reader reads and a person does not see. */
const drawn = (text: string | RegExp): HTMLElement => {
  const element = screen.getByText(text);
  expect(element.closest('[hidden]')).toBeNull();
  return element;
};

beforeEach(() => {
  vi.mocked(useAnswer).mockReset().mockReturnValue(idle);
  vi.mocked(runtime.runAction).mockReset();
});

// The read-only guarantee at the UI: a connection without `changes: true` shows no change and runs none.
test('a cluster without the opt-in shows no change', () => {
  for (const changes of [false, undefined]) {
    const { container, unmount } = render(<ChangesCard connection={connection} cluster={clusterWith(changes)} reference={reference} />);
    expect(container.textContent).toBe('');
    unmount();
  }
  expect(runtime.runAction).not.toHaveBeenCalled();
});

test('a change runs only from its review, with the revision of its dry run', async () => {
  vi.mocked(useAnswer).mockImplementation((_c, _a, params) =>
    params === undefined ? idle : { data: { action: 'unset-flag', revision: 'c1:abc', warnings: ['noout is set since …'], blockers: [], changes: ['ceph osd unset noout'] }, state: 'ready', code: undefined, message: undefined, retry: () => {} },
  );
  vi.mocked(runtime.runAction).mockResolvedValue({ status: 'ok', value: runtime.jsonToValue({ outcome: 'done', message: 'noout is cleared.', undo: { action: 'set-flag', input: { flag: 'noout' }, text: 'ceph osd set noout' }, window: [] }) });
  render(<ChangesCard connection={connection} cluster={clusterWith(true)} reference={reference} />);
  fireEvent.click(screen.getByRole('button', { name: 'Clear flag…' }));
  expect(runtime.runAction).not.toHaveBeenCalled();
  expect(screen.getByText('ceph osd unset noout')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Run this change' }));
  await waitFor(() => expect(drawn('noout is cleared.')).toBeTruthy());
  const call = vi.mocked(runtime.runAction).mock.calls[0]![0];
  const request = call.request as runtime.ActionRequest;
  expect(call.reviewed).toBe(true);
  expect(request.action).toBe('unset-flag');
  expect(request.reference).toBe(reference);
  expect(runtime.valueToJSON(request.input)).toEqual({ flag: 'noout', revision: 'c1:abc' });
  // The button names the change it plans, and plans exactly that one.
  fireEvent.click(screen.getByRole('button', { name: 'Way back: ceph osd set noout…' }));
  expect(vi.mocked(useAnswer).mock.calls.at(-1)?.[2]).toEqual({ action: 'set-flag', flag: 'noout' });
});

test('an answer without a way back of one command offers none', async () => {
  vi.mocked(useAnswer).mockImplementation((_c, _a, params) =>
    params === undefined ? idle : { data: { action: 'set-flag', revision: 'c1:abc', warnings: [], blockers: [], changes: ['ceph osd set norebalance'] }, state: 'ready', code: undefined, message: undefined, retry: () => {} },
  );
  vi.mocked(runtime.runAction).mockResolvedValue({ status: 'ok', value: runtime.jsonToValue({ outcome: 'done', message: 'The flags are now over the change limits. Clear norecover, then nobackfill.', window: [] }) });
  render(<ChangesCard connection={connection} cluster={clusterWith(true)} reference={reference} />);
  fireEvent.click(screen.getByRole('button', { name: /^(Set|Clear) flag…$/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Run this change' }));
  await waitFor(() => expect(drawn(/Clear norecover, then nobackfill/)).toBeTruthy());
  expect(screen.queryByRole('button', { name: /Way back|Undo/ })).toBeNull();
});

test('a dry run with a blocker cannot be run', () => {
  vi.mocked(useAnswer).mockImplementation((_c, _a, params) =>
    params === undefined ? idle : { data: { action: 'out-osds', warnings: [], blockers: ['CRUSH finds no other place for 33 placement groups'], changes: ['ceph osd out 2'] }, state: 'ready', code: undefined, message: undefined, retry: () => {} },
  );
  render(<ChangesCard connection={connection} cluster={clusterWith(true)} reference={reference} />);
  fireEvent.change(screen.getByLabelText('OSDs'), { target: { value: 'osd.2' } });
  fireEvent.click(screen.getByRole('button', { name: 'Mark out…' }));
  expect(drawn(/CRUSH finds no other place/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Run this change' }));
  expect(runtime.runAction).not.toHaveBeenCalled();
});

// What the gate or the cluster refused is read by the person, not only by a screen reader.
test('a refused run says why', async () => {
  vi.mocked(useAnswer).mockImplementation((_c, _a, params) =>
    params === undefined ? idle : { data: { action: 'set-flag', revision: 'c1:abc', warnings: [], blockers: [], changes: ['ceph osd set norecover'] }, state: 'ready', code: undefined, message: undefined, retry: () => {} },
  );
  vi.mocked(runtime.runAction).mockResolvedValue({ status: 'error', code: 'CONFLICT', message: 'Not made: noout together with norecover or nobackfill leaves a failed OSD in and its data not rebuilt. Clear one first.' });
  render(<ChangesCard connection={connection} cluster={clusterWith(true)} reference={reference} />);
  fireEvent.click(screen.getByRole('button', { name: 'Clear flag…' }));
  fireEvent.click(screen.getByRole('button', { name: 'Run this change' }));
  await waitFor(() => expect(drawn(/noout together with norecover/)).toBeTruthy());
  expect(drawn('Not changed')).toBeTruthy();
});

test('outcomes and ids', () => {
  const meanwhile = resultOf({ status: 'ok', value: runtime.jsonToValue({ outcome: 'done', message: 'osd.1 out. The cluster changed meanwhile, besides this change: osd.2 is out.', window: ['osd.2 is out'], meanwhile: [] }) });
  expect(meanwhile.tone).toBe('warning');
  expect(meanwhile.title).toBe('Done, and the cluster changed meanwhile');
  expect(meanwhile.text).toContain('besides this change: osd.2 is out');
  expect(resultOf({ status: 'error', code: 'CONFLICT', message: 'Not changed: x' }).title).toBe('Not changed');
  expect(resultOf({ status: 'error', code: 'UNAVAILABLE', message: 'not known' }).title).toBe('Outcome not known');
  expect(resultOf({ status: 'error', code: 'PARTIAL_RESULT', message: 'part' }).title).toBe('Outcome not known');
  expect(osdIDs('osd.3, 5 5')).toEqual([3, 5]);
  expect(osdIDs('osd.x')).toBeUndefined();
  expect(osdIDs('')).toBeUndefined();
});
