import { expect, test } from 'vitest';

import type { BucketBody } from '../ceph';
import { crushModel } from './crush';
import { mapLayout, neighbour, sizesOf } from './map';
import { buckets, osd } from './testing';
import { squarify } from './treemap';

const area = ({ w, h }: { readonly w: number; readonly h: number }) => w * h;

test('areas are in proportion, fill the rectangle and stay in it', () => {
  const sizes = [6, 6, 4, 3, 2, 2, 1, 0];
  const rects = squarify(sizes, { x: 10, y: 20, w: 600, h: 400 });
  sizes.forEach((size, i) => expect(area(rects[i]!)).toBeCloseTo((size / 24) * 240_000, 3));
  for (const rect of rects) {
    expect(rect.x).toBeGreaterThanOrEqual(10);
    expect(rect.y).toBeGreaterThanOrEqual(20);
    expect(rect.x + rect.w).toBeLessThanOrEqual(610.001);
    expect(rect.y + rect.h).toBeLessThanOrEqual(420.001);
  }
});

test('an OSD without a size keeps a place on the map', () => {
  const model = crushModel(buckets, [osd(0, { kb: 3000 }), osd(1, { kb: undefined, kb_used: undefined }), osd(4, { kb: 1000 })]);
  const sizes = sizesOf(model.roots, 'capacity');
  expect(sizes.get('o1')).toBe(2000);
  expect(mapLayout(model.roots, 'capacity', 600, 400).cells.map((cell) => cell.node.name).sort()).toEqual(['osd.0', 'osd.1', 'osd.4']);
});

test('a host whose OSDs would be too small to see is one cell', () => {
  const hosts: BucketBody[] = Array.from({ length: 100 }, (_, i) => ({ id: -2 - i, name: `h${i}`, type: 'host', alg: 'straw2', weight: 10, parent: -1, children: Array.from({ length: 10 }, (_unused, j) => i * 10 + j) }));
  const model = crushModel([{ id: -1, name: 'default', type: 'root', alg: 'straw2', weight: 1000, children: hosts.map((host) => host.id) }, ...hosts], Array.from({ length: 1000 }, (_, i) => osd(i)));
  const small = mapLayout(model.roots, 'capacity', 300, 200).cells;
  expect(small).toHaveLength(100);
  expect(small.every((cell) => cell.node.type === 'host')).toBe(true);
  expect(mapLayout(model.roots, 'capacity', 1200, 800).cells).toHaveLength(1000);
});

test('the arrow keys go to the cell beside, and stay at an edge', () => {
  const model = crushModel(buckets, [osd(0), osd(1), osd(2), osd(3)]);
  const { cells } = mapLayout(model.roots, 'capacity', 400, 400);
  const left = cells.reduce((a, b) => (b.rect.x < a.rect.x || (b.rect.x === a.rect.x && b.rect.y < a.rect.y) ? b : a));
  const right = neighbour(cells, left.node.key, 'right')!;
  expect(right).not.toBe(left.node.key);
  expect(neighbour(cells, right, 'left')).toBe(left.node.key);
  expect(neighbour(cells, left.node.key, 'left')).toBe(left.node.key);
  expect(neighbour(cells, undefined, 'left')).toBe(cells[0]!.node.key);
});
