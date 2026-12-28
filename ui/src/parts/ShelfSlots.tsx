import { KeyValue, Link, Notice, Status, type KeyValueRow } from '@omniviewdev/kit';
import { useEffect, useId, useRef, type KeyboardEvent } from 'react';

import { counted, formatPercent, type ShelfDrive, type ShelfSlot, type SlotOSD } from '../ceph';
import { osdLink } from '../links';
import { holdsLast, stayWords } from '../model/pull';
import { byReason, helpedWords, ROLE_WORDS, serialWords, slotName, slotNumber, slotTold, type SlotTold } from '../model/shelves';
import styles from './parts.module.css';
import { AskCeph, PullVerdict } from './PullVerdict';
import shelf from './shelf.module.css';

/** A slot in one sentence, for a reader and as its tip. */
const spoken = (slot: ShelfSlot, told: SlotTold): string => [slotName(slot), told.word, told.text, stayWords(slot.pull)?.toLowerCase() ?? ''].filter((part) => part !== '').join(', ');

/** The tile that the arrow keys go to: the next in the order, or the nearest in the row above or below. */
function nextOf(tiles: readonly HTMLElement[], at: number, key: string): number | undefined {
  switch (key) {
    case 'ArrowRight':
      return Math.min(at + 1, tiles.length - 1);
    case 'ArrowLeft':
      return Math.max(at - 1, 0);
    case 'Home':
      return 0;
    case 'End':
      return tiles.length - 1;
    case 'ArrowDown':
    case 'ArrowUp': {
      const from = tiles[at];
      if (from === undefined) return 0;
      const same = tiles.flatMap((tile, i) => (tile.offsetLeft === from.offsetLeft && (key === 'ArrowDown' ? tile.offsetTop > from.offsetTop : tile.offsetTop < from.offsetTop) ? [i] : []));
      return (key === 'ArrowDown' ? same[0] : same[same.length - 1]) ?? at;
    }
    default:
      return undefined;
  }
}

const osdWords = (osd: SlotOSD): string => [osd.up ? 'up' : 'down', osd.in ? 'in' : 'out', ...(osd.class === undefined ? [] : [osd.class]), ...(osd.role !== 'data' || osd.utilization === undefined ? [] : [`${formatPercent(osd.utilization)} used`])].join(', ');

/** Everything that is known of one slot. */
function SlotDetail({ slot, told, drive, sensitive, aged, flags }: { readonly slot: ShelfSlot; readonly told: SlotTold; readonly drive: ShelfDrive | undefined; readonly sensitive: boolean; readonly aged: boolean; readonly flags: readonly string[] }) {
  const facts = { aged, flags, osds: slot.osds };
  const helped = helpedWords(slot.osds);
  const reason = slot.reason ?? slot.use_reason;
  const rows: readonly KeyValueRow[] = [
    { label: 'State', value: told.role === undefined ? told.word : <Status role={told.role}>{told.word}</Status> },
    ...(slot.osds.length === 0
      ? []
      : [{
          label: slot.osds.length === 1 ? 'OSD' : 'OSDs',
          value: (
            <span className={styles.subjects}>
              {slot.osds.map((osd) => (
                <span key={`${osd.id}-${osd.role}`}>
                  <Link to={osdLink(osd.id)}>{`osd.${osd.id}`}</Link>
                  {` ${ROLE_WORDS[osd.role]}: ${osdWords(osd)}`}
                </span>
              ))}
            </span>
          ),
        }]),
    ...(drive === undefined
      ? []
      : [
          { label: 'Drive', value: drive.model ?? 'Model not reported' },
          { label: 'Serial number', value: drive.serial === undefined ? serialWords(drive, sensitive) : <span className={shelf.mono}>{drive.serial}</span> },
          ...(drive.paths.length === 0 ? [] : [{ label: 'Reached as', value: drive.paths.map((path) => `${path.device} on ${path.host}`).join(', ') }]),
        ]),
    ...(slot.same === undefined || slot.same.length === 0 ? [] : [{ label: 'Also numbered', value: slot.same.join(', ') }]),
  ];
  return (
    <section className={shelf.detail} data-detail="" aria-label={slotName(slot)}>
      <h3 className={styles.actionTitle}>{slotName(slot)}</h3>
      {slot.pull === undefined ? null : <PullVerdict pull={slot.pull} facts={facts} />}
      {helped === undefined ? null : <Notice tone="warning">{helped}</Notice>}
      <KeyValue labelWidth={130} rows={rows} />
      {reason === undefined || reason === '' ? null : <p className={styles.prose}>{reason}</p>}
      <AskCeph pull={slot.pull} facts={facts} />
    </section>
  );
}

/** How many reasons are listed under a shelf. Every slot tells its own when it is chosen. */
const REASONS = 4;

/** Why slots are not known, each reason once. */
function Doubts({ slots }: { readonly slots: readonly ShelfSlot[] }) {
  const doubtful = byReason(slots.filter((slot) => ['unknown', 'unsure', 'unseen'].includes(slotTold(slot).look)), (slot) => slot.reason ?? slot.use_reason ?? 'No reason was given.');
  if (doubtful.length === 0) return null;
  const rest = doubtful.slice(REASONS).reduce((sum, { items }) => sum + items.length, 0);
  return (
    <ul className={styles.evidence} aria-label="Slots that are not known">
      {doubtful.slice(0, REASONS).map(({ reason, items }) => (
        <li key={reason}>{`${items.length === 1 ? 'Slot' : 'Slots'} ${items.slice(0, 12).map(slotNumber).join(', ')}${items.length > 12 ? ` and ${items.length - 12} more` : ''}: ${reason}`}</li>
      ))}
      {rest === 0 ? null : <li>{`${counted(rest, 'more slot', 'more slots')} ${rest === 1 ? 'is' : 'are'} not fully known. Choose one to read why.`}</li>}
    </ul>
  );
}

export type ShelfSlotsProps = {
  readonly name: string;
  readonly slots: readonly ShelfSlot[];
  readonly drives: ReadonlyMap<string, ShelfDrive>;
  readonly sensitive: boolean;
  /** The data behind the verdicts is old. */
  readonly aged: boolean;
  /** The flags of the cluster. */
  readonly flags: readonly string[];
  /** The OSDs whose DB drive has failed. */
  readonly noDB: ReadonlySet<number>;
  readonly selected: string | undefined;
  /** Counts the times a slot was asked for from elsewhere on the page. */
  readonly asked?: number;
  readonly onSelect: (slot: string) => void;
};

/**
 * The slots of a shelf in the order of their numbers. No host reports how the front of a shelf looks, so nothing here pretends to: the number is what a person takes to the shelf. It is one list of choices with one Tab stop, and
 * the slot that is chosen is told in full below.
 */
export function ShelfSlots({ name, slots, drives, sensitive, aged, flags, noDB, selected, asked, onSelect }: ShelfSlotsProps) {
  const root = useRef<HTMLDivElement>(null);
  const prefix = useId();
  const at = slots.findIndex((slot) => slot.id === selected);
  const slot = slots[at];
  // What is chosen comes into view with what is told of it, also when it is asked for again.
  useEffect(() => {
    if (selected === undefined) return;
    const list = root.current;
    list?.parentElement?.querySelector('[data-detail]')?.scrollIntoView?.({ block: 'nearest' });
    list?.querySelector('[aria-selected="true"]')?.scrollIntoView?.({ block: 'nearest' });
  }, [selected, asked]);
  // The keyboard follows a press of "Show the slot".
  useEffect(() => {
    if ((asked ?? 0) > 0) root.current?.focus({ preventScroll: true });
  }, [asked]);
  const onKeyDown = (event: KeyboardEvent) => {
    const tiles = [...(root.current?.children ?? [])] as HTMLElement[];
    const next = nextOf(tiles, Math.max(at, 0), event.key);
    const target = next === undefined ? undefined : slots[at < 0 && event.key !== 'End' ? 0 : next];
    if (target === undefined) return;
    event.preventDefault();
    onSelect(target.id);
  };
  return (
    <div className={styles.pane}>
      <div
        ref={root}
        className={shelf.grid}
        role="listbox"
        aria-label={`Slots of ${name}`}
        aria-activedescendant={slot === undefined ? undefined : `${prefix}${at}`}
        tabIndex={0}
        onKeyDown={onKeyDown}
        onClick={(event) => {
          const id = (event.target as HTMLElement).closest<HTMLElement>('[data-slot]')?.dataset.slot;
          if (id !== undefined) onSelect(id);
        }}
      >
        {slots.map((item, i) => {
          const told = slotTold(item, noDB);
          return (
            <div key={item.id} id={`${prefix}${i}`} role="option" aria-selected={item.id === selected} aria-label={spoken(item, told)} title={spoken(item, told)} className={shelf.slot} data-slot={item.id} data-look={told.look} data-last={holdsLast(item.pull) ? '' : undefined}>
              <span className={shelf.number}>{slotNumber(item)}</span>
              <span className={shelf.word}>{told.role === undefined ? told.word : <Status role={told.role}>{told.word}</Status>}</span>
              {told.text === '' ? null : <span className={shelf.text}>{told.text}</span>}
              {stayWords(item.pull) === undefined ? null : <span className={shelf.stay}>{stayWords(item.pull)}</span>}
            </div>
          );
        })}
      </div>
      {slot === undefined ? null : <SlotDetail slot={slot} told={slotTold(slot, noDB)} aged={aged} flags={flags} drive={slot.drive === undefined ? undefined : drives.get(slot.drive)} sensitive={sensitive} />}
      <Doubts slots={slots} />
    </div>
  );
}
