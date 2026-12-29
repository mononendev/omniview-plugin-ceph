import type { Cell, RatioCell, StatusRole } from '@omniviewdev/kit';
import type { DetailKvRow, DetailKvSection, DetailSection } from '@omniviewdev/runtime/ui/pages/v1';

import { absentWord, absentWords, formatBytes, formatPercent, isStale, isUpdating, partLabel, partName, partRole, type Unread } from '../ceph';

export const text = (value: string | number | undefined, reason?: string): Cell => (value === undefined || value === '' ? { kind: 'none', ...(reason === undefined ? {} : { reason }) } : { kind: 'text', text: String(value) });
export const mono = (value: string | undefined, reason?: string): Cell => (value === undefined || value === '' ? { kind: 'none', ...(reason === undefined ? {} : { reason }) } : { kind: 'text', text: value, mono: true });
export const status = (label: string, role: StatusRole, tip?: string): Cell => ({ kind: 'status', label, role, ...(tip === undefined || tip === '' ? {} : { tip }) });
export const yesNo = (value: boolean | undefined): Cell => (value === undefined ? { kind: 'none', reason: 'The cluster did not report it' } : { kind: 'bool', value, trueLabel: 'yes', falseLabel: 'no' });

type Body = { readonly unread?: readonly Unread[] };

/** What stands for a value that a part of the cluster would fill: the word of the part's state, or the dash when the cluster did not report it. */
export function absent(body: Body, part: string): Cell {
  const word = absentWord(body, part);
  return word === undefined ? { kind: 'none', reason: absentWords(body, part) } : { kind: 'text', text: word, tip: absentWords(body, part) };
}

const kept = (value: string, body: Body, part: string): Cell => ({ kind: 'text', text: value, ...(isStale(body, part) ? { tip: `Old: ${partName(part).toLowerCase()} could not be read again` } : {}) });

/** A size that a part of the cluster fills, or why it is absent. */
export const bytes = (value: number | undefined, body: Body, part: string): Cell => (value === undefined ? absent(body, part) : kept(formatBytes(value), body, part));
export const known = (value: string | number | undefined, body: Body, part: string): Cell => (value === undefined || value === '' ? absent(body, part) : kept(String(value), body, part));
/** A share that a part fills. One that is old is told in words: a bar would show it as the use of now. */
export const ratio = (value: number | undefined, label: string, body: Body, part: string, thresholds: RatioCell['thresholds']): Cell =>
  value === undefined ? absent(body, part) : isStale(body, part) ? kept(`${formatPercent(100 * value)}, old`, body, part) : { kind: 'ratio', value, label, ...(thresholds === undefined ? {} : { thresholds }) };

/** Name and value pairs as a section, without the pairs whose cell is undefined. */
export function pairs(id: string, title: string, rows: ReadonlyArray<readonly [label: string, cell: Cell | undefined, wide?: boolean]>, more: Partial<Pick<DetailKvSection, 'placement' | 'columns' | 'labelWidth'>> = {}): DetailKvSection {
  return { kind: 'kv', id, title, labelWidth: 160, ...more, rows: rows.flatMap(([label, cell, wide]): DetailKvRow[] => (cell === undefined ? [] : [{ label, cell, ...(wide === true ? { wide } : {}) }])) };
}

/** The parts of the record that are not fresh, each with its state: a page says it before it shows old or missing values. */
export function freshnessSection(body: Body): readonly DetailSection[] {
  const unread = (body.unread ?? []).filter((note) => !isUpdating(note));
  if (unread.length === 0) return [];
  return [
    {
      kind: 'list', id: 'unread', title: 'Not fresh', priority: 1, count: unread.length, placement: 'main',
      rows: unread.map((note) => ({
        id: note.part,
        lead: { kind: 'status', label: partLabel(note), role: partRole(note) },
        title: { kind: 'text', text: partName(note.part) },
        detail: note.data_at === undefined ? 'There is no data from it.' : `The data is from ${new Date(note.data_at).toLocaleString()}.`,
      })),
    },
  ];
}
