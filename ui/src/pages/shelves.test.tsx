import { LinkProvider } from '@omniviewdev/kit';
import { fireEvent, render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { expect, test } from 'vitest';

import type { Shelf, ShelfHost, ShelfLook, ShelfSlot, Shelves, SlotOSD } from '../ceph';
import { drivesOf, lookTold, physicalGroups, slotTold } from '../model/shelves';
import { ShelfSlots } from '../parts/ShelfSlots';
import { ShelvesBody } from './shelves';

// The fixtures name no real hardware.
const slot = (number: number, over: Partial<ShelfSlot> = {}): ShelfSlot => ({ id: `slot/500a0002/b${number}`, key: `b${number}`, number, state: 'empty', osds: [], hosts: ['ceph1', 'ceph2'], ...over });
const osd = (id: number, over: Partial<SlotOSD> = {}): SlotOSD => ({ id, role: 'data', up: true, in: true, ...over });
const SLOTS: readonly ShelfSlot[] = [
  slot(0, { state: 'occupied', use: 'osd', drive: 'd1', osds: [osd(10, { class: 'hdd', utilization: 41 })] }),
  slot(1, { state: 'occupied', use: 'osd', osds: [osd(11, { up: false })] }),
  slot(2),
  slot(3, { state: 'unknown', reason: 'The hosts name different drives in this slot.' }),
  slot(4, { state: 'unknown', reason: 'The hosts name different drives in this slot.' }),
];
const shelf: Shelf = { id: 'enclosure/500a0002', name: 'TESTCO SHELF24 …0a0002', hosts: ['ceph1', 'ceph2'], scale: 'kernel_and_firmware', osds: [10, 11], unplaced: [12], notes: [], slot_count: 5, states: { occupied: 2, empty: 1, unknown: 2 } };
const host = (name: string, over: Partial<ShelfHost> = {}): ShelfHost => ({ name, state: 'read', osds: [], shelves: [shelf.id], drives: 4, behind: [10, 11], behind_unplaced: [12], ...over });
const answer = (over: Partial<Shelves> = {}): Shelves => ({
  broker: 'on', sensitive: true, hosts: [host('ceph1'), host('ceph2', { state: 'failed', reason: 'Login refused: the node refused the key.', needs_retry: true })], shelves: [shelf], drives: [], look: [], anywhere: [], osds: [], crush: [], actions: [], placed: 2, unplaced: 1, ...over,
});
const inPage = (content: ReactNode) => render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}>{content}</LinkProvider>);
const show = (data: Shelves, onShow: (shelf: string, slot: string) => void = () => {}) =>
  inPage(<ShelvesBody data={data} openPage={() => {}} onRetry={() => {}} busy={undefined} error={undefined} at={undefined} onShow={onShow} slotsOf={(item) => <p>{`slots of ${item.id}`}</p>} />);
const showSlots = (slots: readonly ShelfSlot[], selected?: string, sensitive = true, onSelect: (slot: string) => void = () => {}) =>
  inPage(<ShelfSlots name={shelf.name} slots={slots} drives={drivesOf({ drives: [{ ref: 'd1', model: 'TEST DISK', paths: [], ...(sensitive ? { serial: 'SER1' } : {}) }] })} sensitive={sensitive} selected={selected} onSelect={onSelect} />);

test('a slot that is not known is never shown as empty, and a reason is told once for its slots', () => {
  showSlots(SLOTS);
  expect(screen.getAllByRole('option', { name: /Empty/ })).toHaveLength(1);
  expect(screen.getAllByRole('option', { name: /Not known/ })).toHaveLength(2);
  expect(screen.getByText('Slots 3, 4: The hosts name different drives in this slot.')).toBeInTheDocument();
});

test('many different reasons do not bury the shelf: the first are told, the others are counted', () => {
  showSlots(Array.from({ length: 21 }, (_, i) => slot(i, { state: 'occupied', use: 'unknown', use_reason: `osd.${100 + i} may use it.` })));
  expect(screen.getAllByRole('listitem')).toHaveLength(5);
  expect(screen.getByText(/17 more slots are not fully known/)).toBeInTheDocument();
});

test('a DB drive is not told as failed when an OSD that uses it is down', () => {
  const db = slot(5, { state: 'occupied', use: 'osd', osds: [osd(1, { role: 'db', up: false }), osd(2, { role: 'db' }), osd(3, { role: 'db' })] });
  expect(slotTold(db)).toMatchObject({ look: 'shared', word: 'DB', text: '1 of 3 down' });
  showSlots([db], db.id);
  expect(screen.getByText(/3 OSDs keep the DB or WAL on this drive and stop when it is pulled/)).toBeInTheDocument();
});

test('a drive whose use is not known does not look free', () => {
  expect(slotTold(slot(6, { state: 'occupied', use: 'unknown' })).look).toBe('unsure');
  expect(slotTold(slot(6, { state: 'occupied', use: 'none' })).look).toBe('free');
});

test('a serial number that is held back is told apart from one that is missing', () => {
  const { unmount } = showSlots(SLOTS, SLOTS[0]?.id, false);
  expect(screen.getByText('Hidden by the cluster file')).toBeInTheDocument();
  unmount();
  showSlots(SLOTS, SLOTS[0]?.id);
  expect(screen.getByText('SER1')).toBeInTheDocument();
});

test('the arrow keys choose the next slot', () => {
  const chosen: string[] = [];
  showSlots(SLOTS, SLOTS[0]?.id, true, (id) => chosen.push(id));
  fireEvent.keyDown(screen.getByRole('listbox'), { key: 'ArrowRight' });
  fireEvent.keyDown(screen.getByRole('listbox'), { key: 'End' });
  expect(chosen).toEqual([SLOTS[1]?.id, SLOTS[4]?.id]);
});

const down: ShelfLook = { why: 'down', osds: [osd(11, { up: false }), osd(7, { role: 'db' })], shelf: shelf.id, shelf_name: shelf.name, slot: 'slot/500a0002/b1', slot_number: 1, host: 'ceph1', model: 'TEST DISK', serial: 'SER11' };

test('the disk to pull is named by slot, shelf and serial number, with the OSDs that would stop with it', () => {
  const shown: string[] = [];
  show(answer({ look: [down] }), (_shelf, at) => shown.push(at));
  expect(screen.getByRole('heading', { name: `Slot 1 of ${shelf.name}` })).toBeInTheDocument();
  expect(screen.getByText('SER11')).toBeInTheDocument();
  expect(screen.getByText('Before you pull it: osd.7 keeps the DB or WAL on it. It stops when it is pulled.')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Show the slot' }));
  expect(shown).toEqual(['slot/500a0002/b1']);
});

test('an OSD without a known slot is not given one', () => {
  const told = lookTold({ why: 'down', osds: [osd(50, { up: false })], reason: 'No block device.' });
  expect(told.where).toBe('osd.50: the slot is not known');
});

test('no disk to look at is good news only when everything was read', () => {
  const { unmount } = show(answer());
  expect(screen.getByText(/Not everything was read/)).toBeInTheDocument();
  unmount();
  show(answer({ hosts: [host('ceph1')], unplaced: 0 }));
  expect(screen.getByText(/No OSD is down or out/)).toBeInTheDocument();
});

test('a host whose broker waits for a person offers Try again, with why', () => {
  show(answer());
  expect(screen.getByText(/ceph2 is not read: Login refused/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument();
  expect(screen.getByText(/devices of osd\.12 are not all known/)).toBeInTheDocument();
});

test('without the broker the page says how to turn it on', () => {
  show(answer({ broker: 'off', reason: 'The shelf views read the drives of each host with the systems broker.', fix: 'Set broker: {enabled: true} in the ssh section of the cluster in clusters.yaml.', hosts: [], shelves: [] }));
  expect(screen.getByText('Shelves are not read for this cluster')).toBeInTheDocument();
  expect(screen.getByText(/broker: \{enabled: true\}/)).toBeInTheDocument();
});

test('a shelf and the disks behind a host are groups of the simulator, with the OSDs that may also be in them', () => {
  const { groups, unknown, unread, maybe } = physicalGroups(answer(), { shelves: new Set([shelf.id, 'enclosure/gone']), behind: new Set(['ceph1', 'ceph2']) });
  expect(groups).toEqual([
    { name: `shelf ${shelf.name}`, osds: [10, 11] },
    { name: 'disks behind ceph1', osds: [10, 11] },
  ]);
  // A shelf that is gone and a host that was not read are told, not simulated as nothing.
  expect(unknown).toEqual(['shelf enclosure/gone']);
  expect(unread.map((entry) => entry.name)).toEqual(['ceph2']);
  expect(maybe).toEqual([12]);
});

test('an OSD that may be in every shelf may be lost with any of them, and is told once on the page', () => {
  const data = answer({ anywhere: [13] });
  const chosen = { shelves: new Set([shelf.id]), behind: new Set<string>() };
  expect(physicalGroups(data, chosen).maybe).toEqual([12, 13]);
  expect(physicalGroups(data, { shelves: new Set<string>(), behind: new Set(['ceph1']) }).maybe).toEqual([12, 13]);
  expect(physicalGroups(data, { shelves: new Set<string>(), behind: new Set<string>() }).maybe).toEqual([]);
  show(data);
  expect(screen.getAllByText(/osd\.13/)).toHaveLength(1);
});
