import { Icon } from '@omniviewdev/kit';
import { memo, useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react';

import { counted, formatBytes, formatPercent, type FullLevel, type Ratios } from '../ceph';
import { fullLevel, LEVEL_WORDS, noUseWord, osdState, usedPercent, type CrushNode } from '../model/crush';
import { mapLayout, neighbour, type Direction, type MapCell, type Measure } from '../model/map';
import styles from './parts.module.css';

/** What a pool or a rule adds to the map: which parts it can use, and how many placement groups each OSD holds now. */
export type Use = {
  readonly keys: ReadonlySet<string>;
  /** Absent while it is not known where the copies are. */
  readonly copies: ReadonlyMap<number, number> | undefined;
};

type State = 'well' | 'down' | 'out' | 'gone';

/** The state of a cell: that of its OSD, or the worst below a bucket. */
function stateOf(node: CrushNode): State {
  let out = false;
  let gone = false;
  for (const osd of node.osds) {
    if (!osd.exists || osd.destroyed) gone = true;
    else if (!osd.up) return 'down';
    else if (!osd.in) out = true;
  }
  return out ? 'out' : gone ? 'gone' : 'well';
}

const MARKS: Readonly<Record<Exclude<State, 'well'>, 'close' | 'minus' | 'circle-dashed'>> = { down: 'close', out: 'minus', gone: 'circle-dashed' };

export const copiesOf = (node: CrushNode, use: Use | undefined): number | undefined =>
  use?.copies === undefined ? undefined : node.osds.reduce((sum, osd) => sum + (use.copies!.get(osd.id) ?? 0), 0);

/** What a part of the map is, in one sentence: its name for a reader and its tip. */
export function nodeWords(node: CrushNode, ratios: Ratios | undefined, use: Use | undefined): string {
  const percent = usedPercent(node);
  const level = fullLevel(percent, ratios);
  const words = [
    node.osd === undefined ? `${node.type} ${node.name}, ${counted(node.osds.length, 'OSD')}` : `${node.name}${node.osd.class === undefined ? '' : `, ${node.osd.class}`}`,
    percent === undefined ? `use: ${noUseWord(node).toLowerCase()}` : `${formatPercent(percent)} used of ${formatBytes(node.kb * 1024)}${level === undefined ? '' : `, ${LEVEL_WORDS[level]}`}`,
    node.osd === undefined ? `${node.osds.filter((osd) => osd.up && osd.exists).length} up` : osdState(node.osd).label,
    ...(node.path.length === 0 ? [] : [`in ${node.path[node.path.length - 1]}`]),
  ];
  if (use !== undefined) {
    const copies = copiesOf(node, use);
    words.push(use.keys.has(node.key) ? 'the rule can use it' : 'the rule does not use it');
    if (copies !== undefined && copies > 0) words.push(`${counted(copies, 'copy')} here`);
  }
  return words.join(', ');
}

type CellProps = {
  readonly cell: MapCell;
  readonly id: string;
  readonly ratios: Ratios | undefined;
  readonly use: Use | undefined;
  readonly selected: boolean;
  readonly active: boolean;
};

const box = ({ x, y, w, h }: MapCell['rect']): CSSProperties => ({ left: x, top: y, width: Math.max(w - 1, 1), height: Math.max(h - 1, 1) });

const Cell = memo(function Cell({ cell, id, ratios, use, selected, active }: CellProps) {
  const { node, rect } = cell;
  const percent = usedPercent(node);
  const level: FullLevel | undefined = fullLevel(percent, ratios);
  const state = stateOf(node);
  const copies = copiesOf(node, use);
  const words = nodeWords(node, ratios, use);
  const named = rect.w >= 46 && rect.h >= 20;
  const second = rect.w >= 40 && rect.h >= 38;
  const mark = state === 'well' ? undefined : MARKS[state];
  return (
    <div
      id={id}
      role="option"
      aria-selected={selected}
      aria-label={words}
      title={words}
      className={styles.cell}
      style={box(rect)}
      data-key={node.key}
      data-level={level}
      data-state={state}
      data-dim={use !== undefined && !use.keys.has(node.key) && !(copies !== undefined && copies > 0) ? '' : undefined}
      data-selected={selected ? '' : undefined}
      data-active={active ? '' : undefined}
    >
      {percent === undefined ? null : <span className={styles.fill} style={{ height: `${Math.min(percent, 100)}%` }} />}
      {named ? (
        <span className={styles.cellText}>
          <span>{node.name}</span>
          {second ? <span>{copies !== undefined ? (copies > 0 ? counted(copies, 'copy') : 'no copies') : state === 'gone' ? 'no daemon' : percent === undefined ? noUseWord(node) : formatPercent(percent)}</span> : null}
        </span>
      ) : null}
      {copies !== undefined && copies > 0 ? <span className={styles.copies} /> : null}
      {mark !== undefined && rect.w >= 24 && rect.h >= 24 ? (
        <span className={styles.mark}>
          <Icon name={mark} />
        </span>
      ) : null}
    </div>
  );
});

const KEYS: Readonly<Record<string, Direction>> = { ArrowLeft: 'left', ArrowRight: 'right', ArrowUp: 'up', ArrowDown: 'down' };

export type CrushMapProps = {
  readonly label: string;
  readonly roots: readonly CrushNode[];
  readonly measure: Measure;
  readonly ratios: Ratios | undefined;
  readonly use: Use | undefined;
  readonly selected: string | undefined;
  readonly onSelect: (key: string) => void;
};

/**
 * The hierarchy as areas: a frame for each bucket, a cell for each OSD, as large as its share of the capacity (or of the CRUSH weight). The fill of a cell is its use, its edge, pattern and mark are its state. It is one
 * list of choices with one Tab stop: the arrow keys go to the nearest cell in their direction.
 */
export function CrushMap({ label, roots, measure, ratios, use, selected, onSelect }: CrushMapProps) {
  const root = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState({ width: 0, height: 0 });
  useEffect(() => {
    const element = root.current;
    if (element === null) return undefined;
    const observer = new ResizeObserver(([entry]) => {
      if (entry === undefined) return;
      const { width, height } = entry.contentRect;
      setSize((now) => (Math.abs(now.width - width) < 1 && Math.abs(now.height - height) < 1 ? now : { width, height }));
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  const layout = useMemo(() => mapLayout(roots, measure, size.width, size.height), [roots, measure, size]);
  const active = layout.cells.some((cell) => cell.node.key === selected) ? selected : layout.cells[0]?.node.key;
  const idOf = (key: string): string => `ceph-map-${key}`;
  const onKeyDown = (event: KeyboardEvent) => {
    const direction = KEYS[event.key];
    const next =
      direction !== undefined ? neighbour(layout.cells, active, direction) : event.key === 'Home' ? layout.cells[0]?.node.key : event.key === 'End' ? layout.cells[layout.cells.length - 1]?.node.key : event.key === 'Enter' || event.key === ' ' ? active : undefined;
    if (next === undefined) return;
    event.preventDefault();
    onSelect(next);
  };
  return (
    <div
      ref={root}
      className={styles.map}
      role="listbox"
      aria-label={label}
      aria-activedescendant={active === undefined ? undefined : idOf(active)}
      tabIndex={0}
      onKeyDown={onKeyDown}
      onClick={(event) => {
        const key = (event.target as HTMLElement).closest<HTMLElement>('[data-key]')?.dataset.key;
        if (key !== undefined) onSelect(key);
      }}
    >
      {layout.frames.map(({ node, title, rect, caption }) => (
        <div key={node.key} className={styles.frame} style={box(rect)} aria-hidden="true">
          {caption ? (
            <span className={styles.caption} data-key={node.key} data-selected={selected === node.key ? '' : undefined} title={nodeWords(node, ratios, undefined)}>
              {title}
            </span>
          ) : null}
        </div>
      ))}
      {layout.cells.map((cell) => (
        <Cell key={cell.node.key} cell={cell} id={idOf(cell.node.key)} ratios={ratios} use={use} selected={selected === cell.node.key} active={active === cell.node.key} />
      ))}
    </div>
  );
}

/** The key of the map: every edge, pattern and fill with its words. */
export function MapKey({ use }: { readonly use: boolean }) {
  const cell = (state: State, level: FullLevel | undefined, percent: number) => (
    <span className={`${styles.cell} ${styles.swatch}`} data-state={state} data-level={level} aria-hidden="true">
      <span className={styles.fill} style={{ height: `${percent}%` }} />
    </span>
  );
  return (
    <ul className={styles.key} aria-label="Key">
      <li>{cell('well', undefined, 55)}height of the fill: use</li>
      <li>{cell('well', 'nearfull', 86)}near full</li>
      <li>{cell('well', 'full', 95)}too full</li>
      <li>{cell('down', undefined, 0)}down</li>
      <li>{cell('out', undefined, 0)}out</li>
      <li>{cell('gone', undefined, 0)}no daemon</li>
      {use ? (
        <>
          <li>
            <span className={`${styles.cell} ${styles.swatch}`} aria-hidden="true">
              <span className={styles.copies} />
            </span>
            holds copies
          </li>
          <li>
            <span className={`${styles.cell} ${styles.swatch}`} data-dim="" aria-hidden="true">
              <span className={styles.fill} style={{ height: '55%' }} />
            </span>
            the rule does not use it
          </li>
        </>
      ) : null}
    </ul>
  );
}
