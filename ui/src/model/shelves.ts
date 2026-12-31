import type { StatusRole } from '@omniviewdev/kit';

import { counted, formatCount, type DeviceRole, type LossGroup, type OSDDevice, type Shelf, type ShelfController, type ShelfDrive, type ShelfHost, type ShelfLook, type ShelfSlot, type Shelves, type SlotOSD, type SlotState } from '../ceph';

export type Told = { readonly label: string; readonly role: StatusRole };

export const ROLE_WORDS: Readonly<Record<DeviceRole, string>> = { data: 'data', db: 'DB', wal: 'WAL' };

/** How a slot looks: each has a frame or a ground of its own besides its word, so that no two are told apart by colour alone. */
export type SlotLook = 'down' | 'nodb' | 'out' | 'up' | 'shared' | 'free' | 'unsure' | 'unseen' | 'hidden' | 'empty' | 'unknown';
export type SlotTold = {
  readonly look: SlotLook;
  /** One or two words for the tile. */
  readonly word: string;
  /** The glyph beside the word; none for a slot that holds nothing or of which nothing is known. */
  readonly role: Exclude<StatusRole, 'progress'> | undefined;
  /** What is on the drive. */
  readonly text: string;
};

const NONE: ReadonlySet<number> = new Set();

const few = (names: readonly string[], most = 2): string => (names.length > most ? `${names.slice(0, most - 1).join(', ')} +${names.length - most + 1}` : names.join(', '));

/** The OSDs whose data is on the drive of a slot, and those that keep only their DB or WAL on it. */
export const usersOf = (osds: readonly SlotOSD[]): { readonly data: readonly SlotOSD[]; readonly helped: readonly SlotOSD[] } => {
  const data = osds.filter((osd) => osd.role === 'data');
  return { data, helped: osds.filter((osd) => osd.role !== 'data' && !data.some((own) => own.id === osd.id)) };
};

/**
 * What a slot holds. `noDB` are the OSDs whose DB drive has failed: their own disks may be good. Only an OSD whose data is on the drive makes the drive suspect: a DB drive serves many OSDs, and one of them that is down says nothing against it. A slot that is not known never looks empty.
 */
export function slotTold(slot: ShelfSlot, noDB: ReadonlySet<number> = NONE): SlotTold {
  switch (slot.state) {
    case 'occupied': {
      if (slot.use === 'none') return { look: 'free', word: 'No OSD', role: 'info', text: 'Not used by Ceph' };
      if (slot.use === 'unknown' || slot.osds.length === 0) return { look: 'unsure', word: 'In use?', role: undefined, text: 'Not known' };
      const { data, helped } = usersOf(slot.osds);
      if (data.length === 0) {
        const ids = new Set(helped.map((osd) => osd.id));
        const down = new Set(helped.filter((osd) => !osd.up).map((osd) => osd.id)).size;
        const roles = [...new Set(helped.map((osd) => ROLE_WORDS[osd.role]))].join(', ');
        if (down === ids.size) return { look: 'down', word: `${roles} down`, role: 'error', text: ids.size === 1 ? `osd.${[...ids][0]}` : `All ${ids.size} OSDs` };
        return { look: 'shared', word: roles, role: 'info', text: down === 0 ? counted(ids.size, 'OSD') : `${down} of ${ids.size} down` };
      }
      const text = few([...data.map((osd) => `osd.${osd.id}`), ...(helped.length === 0 ? [] : [`DB of ${new Set(helped.map((osd) => osd.id)).size}`])]);
      const down = data.filter((osd) => !osd.up).length;
      const out = data.filter((osd) => !osd.in).length;
      const part = (count: number, word: string): string => (count === data.length ? word : `${count} ${word.toLowerCase()}`);
      if (down > 0 && data.every((osd) => osd.up || noDB.has(osd.id))) return { look: 'nodb', word: 'No DB', role: 'attention', text };
      if (down > 0) return { look: 'down', word: part(down, 'Down'), role: 'error', text };
      if (out > 0) return { look: 'out', word: part(out, 'Out'), role: 'attention', text };
      return { look: 'up', word: 'Up', role: 'healthy', text };
    }
    case 'empty':
      return { look: 'empty', word: 'Empty', role: undefined, text: '' };
    case 'no_os_device':
      return { look: 'unseen', word: 'Not seen', role: 'attention', text: 'Failed drive?' };
    case 'hidden':
      return { look: 'hidden', word: 'Hidden', role: 'info', text: 'Behind RAID' };
    default:
      return { look: 'unknown', word: 'Not known', role: undefined, text: '' };
  }
}

/** What a pull does to the OSDs that keep only their DB or WAL on the disk of a slot. Those that are down cannot stop any more. */
export function helpedWords(osds: readonly SlotOSD[]): string | undefined {
  const { helped } = usersOf(osds);
  const all = new Set(helped.map((osd) => osd.id)).size;
  const up = new Set(helped.filter((osd) => osd.up).map((osd) => osd.id)).size;
  if (all === 0) return undefined;
  const keep = `${counted(all, 'OSD')} ${all === 1 ? 'keeps' : 'keep'} the DB or WAL on this disk`;
  if (up === all) return `${keep} and ${all === 1 ? 'stops' : 'stop'} when it is pulled.`;
  if (up > 0) return `${keep}. ${up} of them still ${up === 1 ? 'runs' : 'run'} and ${up === 1 ? 'stops' : 'stop'} when it is pulled.`;
  return all === 1 ? `${keep} and is down: this disk or its own disk may have failed.` : `${keep}, and all of them are down: this disk may have failed, not their own disks.`;
}

/** The number of a slot as it is read on a tile, and its name in a sentence. */
export const slotNumber = (slot: Pick<ShelfSlot, 'number' | 'key' | 'label'>): string => slot.label ?? (slot.number === undefined ? slot.key : String(slot.number));
export const slotName = (slot: Pick<ShelfSlot, 'number' | 'key' | 'label'>): string => `Slot ${slotNumber(slot)}`;

const STATE_WORDS: ReadonlyArray<readonly [state: SlotState, words: string]> = [['occupied', 'with a drive'], ['empty', 'empty'], ['no_os_device', 'with a drive that no host sees'], ['hidden', 'behind RAID'], ['unknown', 'not known']];

/** "60 slots: 41 with a drive, 16 empty, 2 not known". */
export const slotsLine = (shelf: Pick<Shelf, 'slot_count' | 'states'> & Partial<Pick<Shelf, 'controller'>>): string => {
  const parts = STATE_WORDS.flatMap(([state, words]) => ((shelf.states[state] ?? 0) === 0 ? [] : [`${shelf.states[state]} ${words}`]));
  if (shelf.slot_count === 0 && shelf.controller !== undefined) return `The hosts list no slot of it; ${counted(shelf.controller.drive_count, 'drive')} behind the same RAID controller, slot not known`;
  return shelf.slot_count === 0 ? 'The hosts list no slot of it' : `${counted(shelf.slot_count, 'slot')}${parts.length === 0 ? '' : `: ${parts.join(', ')}`}`;
};

/** Things with the same reason, told once. */
export function byReason<T>(items: readonly T[], reasonOf: (item: T) => string): ReadonlyArray<{ readonly reason: string; readonly items: readonly T[] }> {
  const groups = new Map<string, T[]>();
  for (const item of items) {
    const reason = reasonOf(item);
    const group = groups.get(reason);
    if (group === undefined) groups.set(reason, [item]);
    else group.push(item);
  }
  return [...groups].map(([reason, members]) => ({ reason, items: members }));
}

const LOOK_TOLD: Readonly<Record<ShelfLook['why'], Told>> = {
  down: { label: 'Down', role: 'error' }, last_copy: { label: 'Keep', role: 'error' }, db_down: { label: 'DB down', role: 'error' }, not_presented: { label: 'Not seen', role: 'attention' }, out: { label: 'Out', role: 'attention' },
};

/** Whether the drive is the likely cause for its OSDs. With one OSD, its data disk is as suspect as its DB drive. */
export const isCause = (look: ShelfLook): boolean => look.why === 'db_down' && new Set(look.osds.map((osd) => osd.id)).size > 1;

/** The OSDs that are down because the drive with their DB has failed. */
export const withoutDB = (looks: readonly ShelfLook[]): ReadonlySet<number> => new Set(looks.flatMap((look) => (isCause(look) ? look.osds.map((osd) => osd.id) : [])));

/** The entries to list, and under each failed DB drive the disks of its OSDs: they are down because of it, so they are no suspects of their own. */
export function foldLooks(looks: readonly ShelfLook[]): { readonly listed: readonly ShelfLook[]; readonly folded: ReadonlyMap<string, readonly ShelfLook[]> } {
  const causes = new Set(looks.flatMap((look) => (isCause(look) ? [look.id] : [])));
  const folded = new Map<string, ShelfLook[]>();
  const listed = looks.filter((look) => {
    if (look.cause === undefined || !causes.has(look.cause)) return true;
    folded.set(look.cause, [...(folded.get(look.cause) ?? []), look]);
    return false;
  });
  return { listed, folded };
}

/** One disk that a person may have to pull: what is wrong, where it is, and whom it would hit besides. */
export function lookTold(look: ShelfLook): { readonly state: Told; readonly where: string; readonly place: string; readonly what: string | undefined; readonly named: readonly number[]; readonly also: string | undefined } {
  const { data, helped } = usersOf(look.osds);
  const ids = (osds: readonly SlotOSD[]): readonly number[] => [...new Set(osds.map((osd) => osd.id))];
  const slot = look.slot === undefined ? undefined : `Slot ${look.slot_label ?? look.slot_number ?? look.slot} of ${look.shelf_name ?? look.shelf ?? 'its shelf'}`;
  const state = LOOK_TOLD[look.why] ?? { label: 'Look', role: 'attention' };
  const place = `${namesOf(ids(data.length === 0 ? look.osds : data))}${slot === undefined ? ', slot not known' : `, ${slot.charAt(0).toLowerCase()}${slot.slice(1)}`}`;
  if (look.why === 'not_presented') return { state, place, where: slot ?? 'A drive in a slot that is not known', what: 'The shelf holds a drive that no host sees', named: [], also: undefined };
  if (look.why === 'db_down') {
    const all = ids(look.osds);
    return {
      state, place, where: slot ?? 'A shared DB drive: the slot is not known', named: all, what: undefined,
      also: all.length === 1 ? `This drive keeps the DB or WAL of ${namesOf(all)}, which is down: this drive or the disk with its data may have failed: look at both.` : `This drive keeps the DB or WAL of ${counted(all.length, 'OSD')}, and all of them are down: it may have failed, not their own disks. Leave those in place.`,
    };
  }
  // Only an OSD that runs can stop.
  const running = data.length > 1 ? ids(data.filter((osd) => osd.up)) : [];
  const helping = ids(helped.filter((osd) => osd.up));
  const also = [
    ...(running.length === 0 ? [] : [`${namesOf(running)} on the same disk ${running.length === 1 ? 'runs' : 'run'}`]),
    ...(helping.length === 0 ? [] : [`${namesOf(helping)} ${helping.length === 1 ? 'keeps' : 'keep'} the DB or WAL on it`]),
  ];
  const hit = running.length + helping.length;
  return {
    state, place, where: slot ?? `${namesOf(ids(data))}: the slot is not known`, what: undefined, named: ids(data),
    also: also.length === 0 ? undefined : `${also.join(', and ')}: ${hit === 1 ? 'it stops' : 'they stop'} when the disk is pulled.`,
  };
}

/** What a host's read says. */
export function hostState(host: ShelfHost): Told {
  switch (host.state) {
    case 'read':
      return host.partial ? { label: 'Read, not complete', role: 'attention' } : { label: 'Read', role: 'healthy' };
    case 'reading':
      return host.upload === undefined ? { label: 'Still reading', role: 'progress' } : { label: host.upload.phase === 'uploading' ? 'Uploading the broker' : 'Starting the broker', role: 'progress' };
    case 'stopped':
      return { label: 'Stopped by you', role: 'attention' };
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

/** Whether the start of a host's broker runs and a person can stop it. */
export const canStop = (host: ShelfHost): boolean => host.state === 'reading' && host.upload !== undefined;

/** Whether a person can ask the broker of a host to start again now. */
export const canRetry = (host: ShelfHost): boolean => host.state !== 'read' && (host.needs_retry === true || host.retry_at !== undefined);

/** Where one device of an OSD is: the slot and the shelf, or undefined when no slot is known. */
export function deviceSlot(device: OSDDevice, shelves: readonly Shelf[]): { readonly slot: string; readonly shelf: string; readonly shelfID: string; readonly slotID: string } | undefined {
  if (device.slot === undefined || device.shelf === undefined) return undefined;
  const shelf = shelves.find((candidate) => candidate.id === device.shelf);
  const slot = shelf?.slots?.find((candidate) => candidate.id === device.slot);
  return { slot: slot === undefined ? device.slot : slotNumber(slot), shelf: shelf?.name ?? device.shelf, shelfID: device.shelf, slotID: device.slot };
}

/** The drives of an answer by the name that slots and devices give them. */
export const drivesOf = (answer: Pick<Shelves, 'drives'>): ReadonlyMap<string, ShelfDrive> => new Map(answer.drives.map((drive) => [drive.ref, drive]));

/** The serial number, or why there is none. A held-back number is not a missing one. */
export const serialWords = (drive: Pick<ShelfDrive, 'serial'> | undefined, sensitive: boolean): string => drive?.serial ?? (sensitive ? 'Not reported' : 'Hidden by the cluster file');

/** The names of OSDs, the first of a long list. */
export const namesOf = (ids: readonly number[], most = 12): string => `${ids.slice(0, most).map((id) => `osd.${id}`).join(', ')}${ids.length > most ? ` and ${formatCount(ids.length - most)} more` : ''}`;

/** What is chosen in the simulator besides CRUSH: shelves by id and hosts whose disks are lost. */
export type Physical = { readonly shelves: ReadonlySet<string>; readonly behind: ReadonlySet<string> };

/** The groups of OSDs that fail together for what is chosen, with the names the result shows, the hosts whose disks were not read, and the OSDs that may also be in them. */
export function physicalGroups(answer: Shelves, chosen: Physical): { readonly groups: readonly LossGroup[]; readonly unknown: readonly string[]; readonly unread: readonly ShelfHost[]; readonly maybe: readonly number[]; readonly concluded: readonly string[] } {
  const groups: LossGroup[] = [];
  const concluded: string[] = [];
  const unknown: string[] = [];
  const unread: ShelfHost[] = [];
  const maybe = new Set<number>();
  for (const id of chosen.shelves) {
    const shelf = answer.shelves.find((candidate) => candidate.id === id);
    if (shelf === undefined) {
      unknown.push(`shelf ${id}`);
      continue;
    }
    groups.push({ name: `shelf ${shelf.name}`, osds: shelf.osds });
    if (shelf.controller !== undefined) concluded.push(controllerWords(shelf, shelf.controller));
    shelf.unplaced.forEach((osd) => maybe.add(osd));
  }
  for (const name of chosen.behind) {
    const host = answer.hosts.find((candidate) => candidate.name === name);
    if (host === undefined) {
      unknown.push(`host ${name}`);
      continue;
    }
    if (host.state !== 'read') {
      unread.push(host);
      continue;
    }
    groups.push({ name: `disks behind ${host.name}`, osds: host.behind });
    host.behind_unplaced.forEach((osd) => maybe.add(osd));
  }
  if (groups.length > 0) answer.anywhere.forEach((osd) => maybe.add(osd));
  const lost = new Set(groups.flatMap((group) => group.osds));
  return { groups, unknown, unread, maybe: [...maybe].filter((osd) => !lost.has(osd)).sort((a, b) => a - b), concluded };
}

/** Why the drives behind a controller are counted in a shelf, for the result of a loss: the membership is concluded, no slot says it. */
export const controllerWords = (shelf: Pick<Shelf, 'name'>, controller: ShelfController): string =>
  `${counted(controller.drive_count, 'drive')} behind the RAID controller (${controller.driver}) of ${controller.host} ${controller.drive_count === 1 ? 'is' : 'are'} counted as part of ${shelf.name}. This is concluded from the controller: it is the only enclosure that the host reports on it, drives in bays without an enclosure processor (rear or internal) are counted too, and the RAID driver gives no slot, so no slot of these drives is known.`;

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
