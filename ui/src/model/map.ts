import type { CrushNode } from './crush';
import { squarify, type Rect } from './treemap';

/** What the map draws: the frame of a bucket with its caption, or a cell for an OSD, or for a bucket whose OSDs would be too small to see. */
export type MapFrame = { readonly kind: 'frame'; readonly node: CrushNode; readonly title: string; readonly rect: Rect; readonly caption: boolean };
export type MapCell = { readonly kind: 'cell'; readonly node: CrushNode; readonly rect: Rect };
export type MapLayout = { readonly frames: readonly MapFrame[]; readonly cells: readonly MapCell[] };

const CAPTION = 18;
/** The mean width of a character of a caption, in px, on the wide side: a caption that would be cut says nothing, so its room goes to the cells. */
const CHARACTER = 7;
const PAD = 3;
/** The smallest mean area of an OSD that is drawn as a cell of its own, in px. */
const MIN_CELL = 110;

export type Measure = 'capacity' | 'weight';

/** The area of a node: the size of its OSDs, or their CRUSH weight. An OSD without the measure still has a place, as large as the mean of the others, because a part that is not there would hide a failed disk. */
export function sizesOf(roots: readonly CrushNode[], measure: Measure): ReadonlyMap<string, number> {
  const sizes = new Map<string, number>();
  const own = (node: CrushNode): number => (measure === 'capacity' ? node.kb : (node.weight ?? 0));
  let sum = 0;
  let known = 0;
  const leaves: CrushNode[] = [];
  const collect = (node: CrushNode): void => {
    if (node.osd !== undefined) {
      leaves.push(node);
      if (own(node) > 0) {
        sum += own(node);
        known += 1;
      }
    }
    node.children.forEach(collect);
  };
  roots.forEach(collect);
  const mean = known === 0 ? 1 : sum / known;
  for (const leaf of leaves) sizes.set(leaf.key, own(leaf) > 0 ? own(leaf) : mean);
  const total = (node: CrushNode): number => {
    if (node.osd !== undefined) return sizes.get(node.key) ?? 0;
    const value = node.children.reduce((acc, child) => acc + total(child), 0);
    sizes.set(node.key, value);
    return value;
  };
  roots.forEach(total);
  return sizes;
}

export function mapLayout(roots: readonly CrushNode[], measure: Measure, width: number, height: number): MapLayout {
  const frames: MapFrame[] = [];
  const cells: MapCell[] = [];
  const sizes = sizesOf(roots, measure);
  const size = (node: CrushNode): number => sizes.get(node.key) ?? 0;

  const place = (nodes: readonly CrushNode[], rect: Rect): void => {
    const rects = squarify(nodes.map(size), rect);
    nodes.forEach((node, i) => draw(node, rects[i]!));
  };
  const draw = (start: CrushNode, rect: Rect): void => {
    if (rect.w <= 0 || rect.h <= 0) return;
    // A bucket whose only content is one bucket is drawn with it, as one frame: "default / room0".
    let node = start;
    const names = [start.name];
    while (node.children.length === 1 && node.children[0]!.osd === undefined) {
      node = node.children[0]!;
      names.push(node.name);
    }
    if (node.osd !== undefined || node.children.length === 0) {
      if (node.osd !== undefined) cells.push({ kind: 'cell', node, rect });
      return;
    }
    if ((rect.w * rect.h) / node.osds.length < MIN_CELL && node.children.every((child) => child.osd !== undefined)) {
      cells.push({ kind: 'cell', node, rect });
      return;
    }
    const title = names.join(' / ');
    const caption = rect.w >= 10 + CHARACTER * title.length && rect.h >= 46;
    frames.push({ kind: 'frame', node, title, rect, caption });
    const top = caption ? CAPTION : PAD;
    const inner = { x: rect.x + PAD, y: rect.y + top, w: rect.w - 2 * PAD, h: rect.h - top - PAD };
    if (inner.w < 4 || inner.h < 4) {
      frames.pop();
      cells.push({ kind: 'cell', node, rect });
      return;
    }
    place(node.children, inner);
  };
  place(roots.filter((root) => root.osds.length > 0), { x: 0, y: 0, w: width, h: height });
  return { frames, cells };
}

export type Direction = 'left' | 'right' | 'up' | 'down';

/** The cell an arrow key goes to: the nearest whose middle is in that direction, where a step aside counts double. */
export function neighbour(cells: readonly MapCell[], from: string | undefined, direction: Direction): string | undefined {
  const start = cells.find((cell) => cell.node.key === from);
  if (start === undefined) return cells[0]?.node.key;
  const cx = start.rect.x + start.rect.w / 2;
  const cy = start.rect.y + start.rect.h / 2;
  let best: string | undefined;
  let distance = Infinity;
  for (const cell of cells) {
    if (cell === start) continue;
    const dx = cell.rect.x + cell.rect.w / 2 - cx;
    const dy = cell.rect.y + cell.rect.h / 2 - cy;
    const ahead = direction === 'left' ? -dx : direction === 'right' ? dx : direction === 'up' ? -dy : dy;
    const aside = Math.abs(direction === 'left' || direction === 'right' ? dy : dx);
    if (ahead <= 0.5) continue;
    const score = ahead + 2 * aside;
    if (score < distance) {
      distance = score;
      best = cell.node.key;
    }
  }
  return best ?? from;
}
