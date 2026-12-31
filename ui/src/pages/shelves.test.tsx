import { LinkProvider, type PageLinkTarget } from '@omniviewdev/kit';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { expect, test } from 'vitest';

import type { Shelf, ShelfController, ShelfHost, ShelfLook, ShelfSlot, Shelves, SlotOSD } from '../ceph';
import { drivesOf, helpedWords, lookTold, physicalGroups, slotsLine, slotTold, withoutDB } from '../model/shelves';
import { BehindDrives } from '../parts/BehindDrives';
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
const show = (data: Shelves, onShow: (shelf: string, slot: string) => void = () => {}, aged = false, openPage: (target: PageLinkTarget) => void = () => {}) =>
  inPage(<ShelvesBody data={data} aged={aged} flags={[]} openPage={openPage} onRetry={() => {}} busy={undefined} error={undefined} at={undefined} onShow={onShow} slotsOf={(item) => <p>{`slots of ${item.id}`}</p>} />);
const showSlots = (slots: readonly ShelfSlot[], selected?: string, sensitive = true, onSelect: (slot: string) => void = () => {}) =>
  inPage(<ShelfSlots name={shelf.name} slots={slots} drives={drivesOf({ drives: [{ ref: 'd1', model: 'TEST DISK', paths: [], ...(sensitive ? { serial: 'SER1' } : {}) }] })} sensitive={sensitive} aged={false} flags={[]} noDB={new Set()} selected={selected} onSelect={onSelect} />);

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
  expect(screen.getByText(/3 OSDs keep the DB or WAL on this disk\. 2 of them still run and stop when it is pulled/)).toBeInTheDocument();
  expect(helpedWords([osd(2, { role: 'db' })])).toBe('1 OSD keeps the DB or WAL on this disk and stops when it is pulled.');
  expect(helpedWords([osd(1, { role: 'db', up: false }), osd(2, { role: 'db', up: false })])).not.toMatch(/stop/);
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

const down: ShelfLook = { id: 'l1', why: 'down', pull: { verdict: 'last_copy', osds: [7, 11], pgs: 3 }, osds: [osd(11, { up: false }), osd(7, { role: 'db' })], shelf: shelf.id, shelf_name: shelf.name, slot: 'slot/500a0002/b1', slot_number: 1, host: 'ceph1', model: 'TEST DISK', serial: 'SER11' };

test('the disk to pull is named by slot, shelf and serial number, with the OSDs that would stop with it', () => {
  const shown: string[] = [];
  show(answer({ look: [down] }), (_shelf, at) => shown.push(at));
  expect(screen.getByRole('heading', { name: `Slot 1 of ${shelf.name}` })).toBeInTheDocument();
  expect(screen.getByText('SER11')).toBeInTheDocument();
  expect(screen.getByText('osd.7 keeps the DB or WAL on it: it stops when the disk is pulled.')).toBeInTheDocument();
  const order = screen.getByText('Do not pull: 3 placement groups have no other complete copy');
  expect(order.compareDocumentPosition(screen.getByText('SER11')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(screen.getByText('ceph osd safe-to-destroy osd.7 osd.11')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Show the slot' }));
  expect(shown).toEqual(['slot/500a0002/b1']);
});

test('an OSD without a known slot is not given one', () => {
  const told = lookTold({ id: 'l2', why: 'down', osds: [osd(50, { up: false })], reason: 'No block device.' });
  expect(told.where).toBe('osd.50: the slot is not known');
});

test('no disk to look at is good news only when everything was read', () => {
  const { unmount } = show(answer());
  expect(screen.getByText(/Not everything was read/)).toBeInTheDocument();
  unmount();
  show(answer({ hosts: [host('ceph1')], unplaced: 0 }));
  expect(screen.getByText(/No OSD is down or out/)).toBeInTheDocument();
  cleanup();
  show(answer({ hosts: [host('ceph1')], unplaced: 0 }), undefined, true);
  expect(screen.getByText('Nothing was found, but the data is old')).toBeInTheDocument();
});

test('a host whose broker waits for a person offers Try again, with why', () => {
  show(answer());
  expect(screen.getByText(/ceph2 is not read: Login refused/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument();
  expect(screen.getByText(/Not every device of osd\.12 has a known slot/)).toBeInTheDocument();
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

test('a failed shared DB drive is one entry, and the disks of its OSDs are no suspects', () => {
  const db: ShelfLook = { id: 'db', why: 'db_down', osds: [osd(1, { role: 'db', up: false }), osd(2, { role: 'db', up: false })], shelf: shelf.id, shelf_name: shelf.name, slot: 's1', slot_number: 1 };
  const own = (id: number): ShelfLook => ({ id: `own${id}`, why: 'down', cause: 'db', osds: [osd(id, { up: false }), osd(id, { role: 'db', up: false })], shelf: shelf.id, shelf_name: shelf.name, slot: `s${id + 5}`, slot_number: id + 5 });
  show(answer({ look: [db, own(1), own(2)] }));
  expect(screen.getAllByRole('button', { name: 'Show the slot' })).toHaveLength(1);
  expect(screen.getByText(/all of them are down: it may have failed, not their own disks/)).toBeInTheDocument();
  expect(screen.getByText(`osd.1, slot 6 of ${shelf.name}`)).toBeInTheDocument();
  const data = slot(6, { state: 'occupied', use: 'osd', osds: [osd(1, { up: false })] });
  expect(slotTold(data, withoutDB([db])).look).toBe('nodb');
  expect(slotTold(data).look).toBe('down');
  expect(slotTold(slot(1, { state: 'occupied', use: 'osd', osds: db.osds })).look).toBe('down');
});

test('a host that is still being read is no failure', () => {
  show(answer({ hosts: [host('ceph1'), host('ceph2', { state: 'reading' })] }));
  expect(screen.getByText(/Reading the drives of ceph2.*updates by itself/)).toBeInTheDocument();
  expect(screen.queryByText(/ceph2 is not read/)).not.toBeInTheDocument();
  expect(screen.getByText(/Nothing was found so far/)).toBeInTheDocument();
});

test('a disk that must stay and has no known slot is told once, before the list', () => {
  show(answer({ look: [{ id: 'l', why: 'down', osds: [osd(50, { up: false })], pull: { verdict: 'last_copy', osds: [50], pgs: 2 }, reason: 'No block device.' }] }));
  expect(screen.getByText(/make sure that it is not the disk of osd\.50/)).toBeInTheDocument();
  expect(screen.getByText('ceph device ls-by-daemon osd.50')).toBeInTheDocument();
});

test('two chosen disks are asked about together, with every OSD that stops with them', () => {
  const opened: PageLinkTarget[] = [];
  const look = (id: number, osds: readonly number[]): ShelfLook => ({ id: `l${id}`, why: 'down', osds: [osd(id, { up: false })], shelf: shelf.id, shelf_name: shelf.name, slot: `s${id}`, slot_number: id, pull: { verdict: 'missing', osds, ...(id === 2 ? { partial: true as const } : {}) } });
  const unseen: ShelfLook = { id: 'n', why: 'not_presented', osds: [], shelf: shelf.id, shelf_name: shelf.name, slot: 's9', slot_number: 9, pull: { verdict: 'unknown', osds: [] } };
  show(answer({ look: [look(1, [1]), look(2, [2, 7]), unseen] }), undefined, false, (target) => opened.push(target));
  const boxes = screen.getAllByRole('checkbox', { name: 'Choose' });
  const ask = screen.getByRole('button', { name: 'What if I pull these together' });
  expect(boxes[2]).toHaveAttribute('aria-disabled', 'true');
  fireEvent.click(boxes[0]!);
  fireEvent.click(ask);
  expect(opened).toEqual([]);
  fireEvent.click(boxes[1]!);
  fireEvent.click(ask);
  expect(screen.getByText('ceph osd safe-to-destroy osd.1 osd.2 osd.7')).toBeInTheDocument();
  expect(opened).toEqual([{ page: 'simulate', params: { osds: '1,2,7', partial: '2,7', mode: 'permanent' } }]);
  expect(screen.getByText(/Other OSDs may be on these disks; the result leaves them out/)).toBeInTheDocument();
});

test('with one OSD on a DB drive both of its disks stay suspects', () => {
  const db: ShelfLook = { id: 'db', why: 'db_down', osds: [osd(1, { role: 'db', up: false })], shelf: shelf.id, shelf_name: shelf.name, slot: 's1', slot_number: 1 };
  const own: ShelfLook = { id: 'own', why: 'down', cause: 'db', osds: [osd(1, { up: false })], shelf: shelf.id, shelf_name: shelf.name, slot: 's6', slot_number: 6, reason: 'Look at both.' };
  show(answer({ look: [db, own] }));
  expect(screen.getAllByRole('button', { name: 'Show the slot' })).toHaveLength(2);
  expect(screen.getByText(/this drive or the disk with its data may have failed: look at both/)).toBeInTheDocument();
  expect(screen.queryByText(/Leave those in place/)).not.toBeInTheDocument();
  expect(slotTold(slot(6, { state: 'occupied', use: 'osd', osds: own.osds }), withoutDB([db])).look).toBe('down');
  expect(slotTold(slot(1, { state: 'occupied', use: 'osd', osds: db.osds }))).toMatchObject({ look: 'down', word: 'DB down', text: 'osd.1' });
  expect(helpedWords(db.osds)).toMatch(/is down: this disk or its own disk may have failed/);
});

const controller: ShelfController = {
  host: 'ceph2', driver: 'megaraid_sas', drive_count: 2,
  note: 'The hosts list no slot of this enclosure. Its drives are concluded from the RAID controller (megaraid_sas) of ceph2: it is the only enclosure that the host reports on that controller, and the drives listed here sit behind it, also those in bays without an enclosure processor (rear or internal bays). The RAID driver gives no slot, so no slot is known for them: a target number of the controller is a device id, not a slot.',
  drives: [
    { drive: 'd7', device: 'sdx', use: 'osd', osds: [osd(30)], pull: { verdict: 'last_copy', osds: [30], pgs: 2 } },
    { drive: 'd8', device: 'sdy', use: 'none', osds: [] },
  ],
};
const backplane: Shelf = { id: 'enclosure/raid', name: 'TESTCO QUUXBP in ceph2', hosts: ['ceph2'], scale: 'unknown', osds: [30], unplaced: [], notes: [], slot_count: 0, states: {}, controller };

test('a shelf whose drives are concluded from the RAID controller says so, names no slot and can be simulated', () => {
  const opened: PageLinkTarget[] = [];
  show(answer({ shelves: [backplane], hosts: [host('ceph2', { shelves: [backplane.id] })] }), undefined, false, (target) => opened.push(target));
  expect(screen.getByText(/concluded from the RAID controller \(megaraid_sas\) of ceph2/)).toBeInTheDocument();
  expect(screen.getByText(/The RAID driver gives no slot/)).toBeInTheDocument();
  expect(screen.getByText(/The hosts list no slot of it; 2 drives behind the same RAID controller, slot not known/)).toBeInTheDocument();
  // The drives are read with the card, as the slots of other shelves are.
  expect(screen.getByText('slots of enclosure/raid')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Simulate its loss' }));
  expect(opened).toEqual([{ page: 'simulate', params: { shelves: 'enclosure/raid', mode: 'permanent' } }]);
});

test('the drives behind a controller are listed with their OSDs and a slot that is not known', () => {
  inPage(<BehindDrives controller={controller} drives={drivesOf({ drives: [{ ref: 'd7', model: 'TEST SSD', serial: 'SER7', paths: [] }, { ref: 'd8', model: 'TEST SSD', serial: 'SER8', paths: [] }] })} sensitive />);
  expect(screen.getAllByText('Not known')).toHaveLength(2);
  expect(screen.getByText('sdx')).toBeInTheDocument();
  expect(screen.getByText('osd.30')).toBeInTheDocument();
  expect(screen.getByText('Do not pull')).toBeInTheDocument();
  expect(screen.getByText('Not used by Ceph')).toBeInTheDocument();
  expect(screen.queryByText(/^Slot \d/)).not.toBeInTheDocument();
});

test('the loss of such a shelf says that its drives are counted from the controller', () => {
  const data = answer({ shelves: [backplane, shelf] });
  const { groups, concluded } = physicalGroups(data, { shelves: new Set([backplane.id]), behind: new Set<string>() });
  expect(groups).toEqual([{ name: `shelf ${backplane.name}`, osds: [30] }]);
  expect(concluded).toHaveLength(1);
  expect(concluded[0]).toMatch(/2 drives behind the RAID controller \(megaraid_sas\) of ceph2 are counted as part of TESTCO QUUXBP in ceph2.*only enclosure that the host reports on it.*rear or internal.*gives no slot/);
  expect(physicalGroups(data, { shelves: new Set([shelf.id]), behind: new Set<string>() }).concluded).toEqual([]);
});

test('a shelf with no slot and no controller is still told as one the hosts list no slot of', () => {
  expect(slotsLine({ slot_count: 0, states: {} })).toBe('The hosts list no slot of it');
  expect(slotsLine({ slot_count: 0, states: {}, controller: { ...controller, drive_count: 1 } })).toBe('The hosts list no slot of it; 1 drive behind the same RAID controller, slot not known');
});

test('a host that uploads its broker shows how far it is, beside a host that is read, and offers to stop it', () => {
  const stopped: string[] = [];
  const uploading = host('ceph2', { state: 'reading', reason: 'Uploading the broker: 2.4 of 6.2 MB, about 40 s left', upload: { phase: 'uploading', sent: 2400000, total: 6200000, seconds_left: 40 } });
  inPage(<ShelvesBody data={answer({ hosts: [host('ceph1'), uploading] })} aged={false} flags={[]} openPage={() => {}} onRetry={() => {}} onStop={(h) => stopped.push(h.name)} busy={undefined} error={undefined} at={undefined} onShow={() => {}} slotsOf={() => null} />);
  expect(screen.getAllByText(/Uploading the broker: 2\.4 of 6\.2 MB, about 40 s left/).length).toBeGreaterThan(0);
  expect(screen.getByText('Uploading the broker')).toBeInTheDocument();
  expect(screen.getByText('Read')).toBeInTheDocument();
  fireEvent.click(screen.getAllByRole('button', { name: 'Cancel the broker upload' })[0]!);
  expect(stopped).toEqual(['ceph2']);
});

test('a host that a person stopped waits for Try again and offers no stop', () => {
  show(answer({ hosts: [host('ceph2', { state: 'stopped', reason: 'You stopped the start of the broker on ceph2. The upload was cut off; the host cleans up its temporary files within about a minute.', needs_retry: true })] }));
  expect(screen.getByText('Stopped by you')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Cancel the broker upload' })).toBeNull();
});

test('while a host uploads the page says so at the top, per host, with progress and Stop, and never sounds like a failure', () => {
  const stopped: string[] = [];
  const uploading = host('ceph2', { state: 'reading', osds: [3], reason: 'Uploading the broker: 2.4 of 6.2 MB, about 40 s left', upload: { phase: 'uploading', sent: 2400000, total: 6200000, seconds_left: 40 } });
  const waiting = host('ceph3', { state: 'reading', reason: 'Waiting for another upload of the broker to end before ceph3 gets it.', upload: { phase: 'waiting', sent: 0, total: 0 } });
  const body = inPage(<ShelvesBody data={answer({ hosts: [uploading, waiting], shelves: [], unplaced: 3 })} aged={false} flags={[]} openPage={() => {}} onRetry={() => {}} onStop={(h) => stopped.push(h.name)} busy={undefined} error={undefined} at={undefined} onShow={() => {}} slotsOf={() => null} />);
  expect(screen.getAllByText(/Uploading the broker: 2\.4 of 6\.2 MB, about 40 s left/).length).toBeGreaterThan(1);
  expect(screen.getAllByText(/Waiting for another upload of the broker to end before ceph3 gets it/).length).toBeGreaterThan(1);
  expect(screen.getByText('Hosts read')).toBeInTheDocument();
  expect(screen.getByText('0 / 2, 1 uploading, 1 being read')).toBeInTheDocument();
  expect(screen.queryByText(/No host was read/)).toBeNull();
  expect(screen.queryByText(/Not everything was read/)).toBeNull();
  expect(screen.queryByText(/is not read/)).toBeNull();
  fireEvent.click(screen.getAllByRole('button', { name: 'Cancel the broker upload' })[0]!);
  expect(stopped).toEqual(['ceph2']);
  body.unmount();
});

test('the cancel button is in the notice of its host and nowhere else, and the sentence ends before what follows', () => {
  const uploading = host('ceph2', { state: 'reading', reason: 'Uploading the broker: 5.1 of 6.4 MB, about 14 s left', upload: { phase: 'uploading', sent: 5100000, total: 6400000, seconds_left: 14 } });
  inPage(<ShelvesBody data={answer({ hosts: [host('ceph1'), uploading] })} aged={false} flags={[]} openPage={() => {}} onRetry={() => {}} onStop={() => {}} busy={undefined} error={undefined} at={undefined} onShow={() => {}} slotsOf={() => null} />);
  expect(screen.getAllByRole('button', { name: 'Cancel the broker upload' })).toHaveLength(1);
  expect(screen.getByText('Uploading the broker: 5.1 of 6.4 MB, about 14 s left. What is shown is not complete; this page updates by itself.')).toBeInTheDocument();
});
