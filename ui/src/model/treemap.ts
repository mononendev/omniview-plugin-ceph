/** A rectangle in px. */
export type Rect = { readonly x: number; readonly y: number; readonly w: number; readonly h: number };

/** The worst ratio of the sides of a row of areas laid along a side. */
function worst(areas: readonly number[], sum: number, side: number): number {
  let max = 0;
  let min = Infinity;
  for (const area of areas) {
    if (area > max) max = area;
    if (area < min) min = area;
  }
  const s2 = sum * sum;
  const w2 = side * side;
  return Math.max((w2 * max) / s2, s2 / (w2 * min));
}

/**
 * Divides a rectangle among sizes so that each area is in proportion to its size and is as near to a square as the order allows (the squarified treemap of Bruls, Huizing and van Wijk). The result is in the order of the
 * sizes. A size of zero or less has an empty rectangle.
 */
export function squarify(sizes: readonly number[], rect: Rect): readonly Rect[] {
  const out: Rect[] = sizes.map(() => ({ x: rect.x, y: rect.y, w: 0, h: 0 }));
  const order = sizes.map((size, index) => ({ size, index })).filter((entry) => entry.size > 0).sort((a, b) => b.size - a.size || a.index - b.index);
  const total = order.reduce((sum, entry) => sum + entry.size, 0);
  if (total <= 0 || rect.w <= 0 || rect.h <= 0) return out;
  const scale = (rect.w * rect.h) / total;
  let { x, y, w, h } = rect;
  let at = 0;
  while (at < order.length) {
    const side = Math.min(w, h);
    const row: number[] = [];
    let sum = 0;
    let ratio = Infinity;
    let end = at;
    while (end < order.length) {
      const area = order[end]!.size * scale;
      const next = worst([...row, area], sum + area, side);
      if (row.length > 0 && next > ratio) break;
      row.push(area);
      sum += area;
      ratio = next;
      end += 1;
    }
    const thick = end === order.length ? (w <= h ? h : w) : sum / side;
    let along = 0;
    row.forEach((area, i) => {
      const length = i === row.length - 1 ? side - along : area / thick;
      out[order[at + i]!.index] = w <= h ? { x: x + along, y, w: length, h: thick } : { x, y: y + along, w: thick, h: length };
      along += length;
    });
    if (w <= h) {
      y += thick;
      h -= thick;
    } else {
      x += thick;
      w -= thick;
    }
    at = end;
  }
  return out;
}
