import type { StatusRole } from '@omniviewdev/kit';

import { counted, type DeviceRole, type LossGroup, type OSDDevice, type OSDPlace, type Shelf, type ShelfHost, type ShelfSlot, type Shelves } from '../ceph';

export type Told = { readonly label: string; readonly role: StatusRole };

export const ROLE_WORDS: Readonly<Record<DeviceRole, string>> = { data: 'data', db: 'DB', wal: 'WAL' };

/** What a slot holds, in one status. A slot that is not known never looks empty. */
export function slotState(slot: ShelfSlot): Told {
  switch (slot.state) {
    case 'occupied': {
      if (slot.use === 'none') return { label: 'Drive, no OSD', role: 'info' };
      if (slot.use === 'unknown') return { label: 'Drive, OSD not known', role: 'attention' };
      const down = slot.osds.filter((osd) => !osd.up).length;
      const out = slot.osds.filter((osd) => !osd.in).length;
      if (down > 0) return { label: slot.osds.length === 1 ? 'Down' : `${down} down`, role: 'error' };
      if (out > 0) return { label: slot.osds.length === 1 ? 'Out' : `${out} out`, role: 'attention' };
      return { label: slot.osds.length === 1 ? 'Up, in' : 'All up, in', role: 'healthy' };
    }
    case 'empty':
      return { label: 'Empty', role: 'stopped' };
    case 'no_os_device':
      return { label: 'Drive not presented', role: 'attention' };
    case 'hidden':
      return { label: 'Behind RAID', role: 'info' };
    default:
      return { label: 'Not known', role: 'info' };
  }
}

/** The name of a slot: its number, else its key. */
export const slotName = (slot: Pick<ShelfSlot, 'number' | 'key' | 'label'>): string => slot.label ?? (slot.number === undefined ? slot.key : `Slot ${slot.number}`);

/** What a host's read says. */
export function hostState(host: ShelfHost): Told {
  switch (host.state) {
    case 'read':
      return host.partial ? { label: 'Read, not complete', role: 'attention' } : { label: 'Read', role: 'healthy' };
    case 'off':
      return { label: 'Broker off', role: 'stopped' };
    case 'not_bundled':
      return { label: 'No broker in this build', role: 'stopped' };
    case 'no_ssh':
      return { label: 'No SSH', role: 'stopped' };
    case 'starting':
      return { label: 'Starting', role: 'info' };
    case 'lost':
      return { label: 'Broker stopped', role: 'attention' };
    default:
      return { label: 'Not read', role: 'error' };
  }
}

/** Whether a person can ask the broker of a host to start again now. */
export const canRetry = (host: ShelfHost): boolean => host.state !== 'read' && (host.needs_retry === true || host.retry_at !== undefined);

/** Why the devices of an OSD are not all known: its own reason, or the first of a device. */
export function placeReason(osd: OSDPlace): string | undefined {
  if (osd.known) return undefined;
  return osd.reason ?? osd.devices.find((device) => device.drive === undefined || (device.slot === undefined && device.reason !== undefined && !device.reason.startsWith('No slot names')))?.reason;
}

/** Where one device of an OSD is, in words. */
export function deviceWhere(device: OSDDevice, shelves: ReadonlyMap<string, Shelf>): string {
  if (device.drive === undefined) return 'Not known';
  if (device.slot === undefined || device.shelf === undefined) return 'No slot';
  const shelf = shelves.get(device.shelf);
  const slot = shelf?.slots.find((candidate) => candidate.id === device.slot);
  return `${slot === undefined ? device.slot : slotName(slot)} of ${shelf?.name ?? device.shelf}`;
}

/** A drive in one line: model and serial number. */
export const driveWords = (device: OSDDevice): string => (device.drive === undefined ? '' : [device.drive.model, device.drive.serial ?? device.drive.wwn].filter((part) => part !== undefined && part !== '').join(' '));

/** What is chosen in the simulator besides CRUSH: shelves by id and hosts whose disks are lost. */
export type Physical = { readonly shelves: ReadonlySet<string>; readonly behind: ReadonlySet<string> };

/** The groups of OSDs that fail together for what is chosen, with the names the result shows, and the OSDs that may also be in them. */
export function physicalGroups(answer: Shelves, chosen: Physical): { readonly groups: readonly LossGroup[]; readonly unknown: readonly string[]; readonly maybe: readonly number[] } {
  const groups: LossGroup[] = [];
  const unknown: string[] = [];
  const maybe = new Set<number>();
  for (const id of chosen.shelves) {
    const shelf = answer.shelves.find((candidate) => candidate.id === id);
    if (shelf === undefined) {
      unknown.push(`shelf ${id}`);
      continue;
    }
    groups.push({ name: `shelf ${shelf.name}`, osds: shelf.osds });
    shelf.unplaced.forEach((osd) => maybe.add(osd));
  }
  for (const name of chosen.behind) {
    const host = answer.hosts.find((candidate) => candidate.name === name);
    if (host === undefined || host.state !== 'read') {
      unknown.push(`drives of ${name}`);
      continue;
    }
    groups.push({ name: `disks behind ${host.name}`, osds: host.behind });
    host.behind_unplaced.forEach((osd) => maybe.add(osd));
  }
  const lost = new Set(groups.flatMap((group) => group.osds));
  return { groups, unknown, maybe: [...maybe].filter((osd) => !lost.has(osd)).sort((a, b) => a - b) };
}

/** What the shelf views need before they can show anything, in words, for a cluster whose broker does not run. */
export function brokerWords(answer: Pick<Shelves, 'broker' | 'reason' | 'fix'>): { readonly title: string; readonly hint: string } | undefined {
  const hint = [answer.reason, answer.fix].filter((part) => part !== undefined && part !== '').join(' ');
  switch (answer.broker) {
    case 'on':
      return undefined;
    case 'off':
      return { title: 'Shelves are not read for this cluster', hint };
    case 'not_bundled':
      return { title: 'This build has no broker', hint };
    default:
      return { title: 'The hosts are not reached over SSH', hint };
  }
}

/** One line on how many OSDs are placed. */
export const placedLine = (answer: Pick<Shelves, 'placed' | 'unplaced'>): string =>
  answer.unplaced === 0 ? `Every OSD is placed (${counted(answer.placed, 'OSD')}).` : `${counted(answer.placed, 'OSD')} placed; the devices of ${counted(answer.unplaced, 'OSD')} are not all known.`;
