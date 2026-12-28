import { LinkProvider } from '@omniviewdev/kit';
import { render, screen } from '@testing-library/react';
import { expect, test } from 'vitest';

import type { Shelf, ShelfHost, ShelfSlot, Shelves } from '../ceph';
import { physicalGroups } from '../model/shelves';
import { ShelvesBody } from './shelves';

// The fixtures name no real hardware.
const slot = (number: number, over: Partial<ShelfSlot> = {}): ShelfSlot => ({ id: `slot/500a0002/b${number}`, key: `b${number}`, number, state: 'empty', osds: [], hosts: ['ceph1', 'ceph2'], ...over });
const shelf: Shelf = {
  id: 'enclosure/500a0002', name: 'TESTCO SHELF24 …0a0002', hosts: ['ceph1', 'ceph2'], scale: 'kernel_and_firmware', osds: [10, 11], unplaced: [12], notes: [],
  slots: [
    slot(0, { state: 'occupied', use: 'osd', drive: { key: 'wwn:naa.5000000000000010', model: 'TEST DISK', paths: [] }, osds: [{ id: 10, role: 'data', up: true, in: true, class: 'hdd', utilization: 41 }] }),
    slot(1, { state: 'occupied', use: 'osd', osds: [{ id: 11, role: 'data', up: false, in: true }] }),
    slot(2),
    slot(3, { state: 'unknown', reason: 'The hosts name different drives in this slot.' }),
  ],
};
const host = (name: string, over: Partial<ShelfHost> = {}): ShelfHost => ({ name, state: 'read', osds: [], shelves: [shelf.id], drives: 4, behind: [10, 11], behind_unplaced: [12], ...over });
const answer = (over: Partial<Shelves> = {}): Shelves => ({
  broker: 'on', hosts: [host('ceph1'), host('ceph2', { state: 'failed', reason: 'Login refused: the node refused the key.', needs_retry: true })], shelves: [shelf], osds: [], crush: [], actions: [], placed: 2, unplaced: 1, ...over,
});
const show = (data: Shelves) =>
  render(
    <LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}>
      <ShelvesBody data={data} openPage={() => {}} onRetry={() => {}} busy={undefined} error={undefined} />
    </LinkProvider>,
  );

test('a slot that is not known is never shown as empty, and says why', () => {
  show(answer());
  const slots = screen.getByRole('list', { name: `Slots of ${shelf.name}` });
  expect(slots.querySelectorAll('[data-state="empty"]')).toHaveLength(1);
  expect(screen.getAllByText('Not known')).toHaveLength(1);
  expect(screen.getByText(/Slot 3: The hosts name different drives/)).toBeInTheDocument();
  expect(screen.getByText('Down')).toBeInTheDocument();
  expect(screen.getByText(/osd\.12 on the hosts of this shelf are not all known/)).toBeInTheDocument();
});

test('a host whose broker waits for a person offers Try again, with why', () => {
  show(answer());
  expect(screen.getByText(/Login refused/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument();
});

test('without the broker the page says how to turn it on', () => {
  show(answer({ broker: 'off', reason: 'The shelf views read the drives of each host with the systems broker.', fix: 'Set broker: {enabled: true} in the ssh section of the cluster in clusters.yaml.', hosts: [], shelves: [] }));
  expect(screen.getByText('Shelves are not read for this cluster')).toBeInTheDocument();
  expect(screen.getByText(/broker: \{enabled: true\}/)).toBeInTheDocument();
});

test('a shelf and the disks behind a host are groups of the simulator, with the OSDs that may also be in them', () => {
  const { groups, unknown, maybe } = physicalGroups(answer(), { shelves: new Set([shelf.id, 'enclosure/gone']), behind: new Set(['ceph1', 'ceph2']) });
  expect(groups).toEqual([
    { name: `shelf ${shelf.name}`, osds: [10, 11] },
    { name: 'disks behind ceph1', osds: [10, 11] },
  ]);
  // A shelf that is gone and a host that was not read are told, not simulated as nothing.
  expect(unknown).toEqual(['shelf enclosure/gone', 'drives of ceph2']);
  expect(maybe).toEqual([12]);
});
