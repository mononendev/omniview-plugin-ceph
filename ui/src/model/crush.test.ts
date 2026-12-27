import { expect, test } from 'vitest';

import { ancestorOf, crushModel, domainsOf, fullLevel, noUseWord, osdState, OUTSIDE, reachOf, searchNodes, startOpen, stepWords, usedPercent } from './crush';
import { buckets, osd } from './testing';

const rule = (...steps: string[]) => ({ steps });

test('the hierarchy sums what is below each bucket and orders its levels', () => {
  const model = crushModel(buckets, [osd(0), osd(1), osd(2), osd(3, { kb_used: 500 }), osd(4), osd(5)]);
  expect(model.types).toEqual(['host', 'root']);
  expect(usedPercent(model.bucketByName.get('hostA')!)).toBe(20);
  expect(model.osdById.get(4)!.path).toEqual(['default', 'hostB']);
  expect(ancestorOf(model, 4, 'host')).toBe('hostB');
  expect(model.byKey.has(OUTSIDE)).toBe(false);
});

test('an OSD that no bucket holds stays in sight', () => {
  const model = crushModel(buckets, [osd(0), osd(9)]);
  expect(model.byKey.get(OUTSIDE)!.children.map((node) => node.name)).toEqual(['osd.9']);
});

test('buckets that hold each other end', () => {
  const model = crushModel([{ id: -1, name: 'a', type: 'root', children: [-2] }, { id: -2, name: 'b', type: 'host', children: [-1, 0], parent: -1 }].map((bucket) => ({ weight: 1, alg: 'straw2', ...bucket })), [osd(0)]);
  expect(model.roots.map((root) => root.name)).toEqual(['a']);
  expect(model.osdById.get(0)!.path).toEqual(['a', 'b']);
});

test('the use of OSDs that did not report it is not zero', () => {
  const model = crushModel(buckets, [osd(0, { kb: undefined, kb_used: undefined, unread: [{ part: 'usage', state: 'denied' }] })]);
  const host = model.bucketByName.get('hostA')!;
  expect(usedPercent(host)).toBeUndefined();
  expect(noUseWord(host)).toBe('Denied');
});

test('a rule reaches only the OSDs of its class that can receive data', () => {
  const model = crushModel(buckets, [osd(0, { class: 'ssd' }), osd(1), osd(2, { in: false }), osd(3, { crush_weight: 0 }), osd(4), osd(5, { exists: false })]);
  const reach = reachOf(rule('take default class hdd', 'chooseleaf firstn 0 type host', 'emit'), model);
  expect([...reach.osds]).toEqual([1, 4]);
  expect(reach.keys.has('b-3')).toBe(true);
  expect(reachOf(rule('take gone'), model).missing).toEqual(['gone']);
});

test('the steps of a rule are told in words, and an unknown step as Ceph writes it', () => {
  expect(domainsOf(rule('take default', 'choose indep 3 type rack', 'chooseleaf indep 2 type host', 'emit'))).toEqual(['rack', 'host']);
  expect(stepWords('take default class ssd')).toBe('Start at default and use only its ssd OSDs');
  expect(stepWords('chooseleaf firstn 0 type host')).toBe('Choose a different host for each copy, and one OSD in each');
  expect(stepWords('choose firstn 0 type osd')).toBe('Choose a different OSD for each copy');
  expect(stepWords('set_choose_tries 100')).toBe('set_choose_tries 100');
});

test('the full ratios are those of the cluster', () => {
  const ratios = { nearfull: 0.6, backfillfull: 0.7, full: 0.8 };
  expect(fullLevel(59.9, ratios)).toBeUndefined();
  expect(fullLevel(60, ratios)).toBe('nearfull');
  expect(fullLevel(75, ratios)).toBe('backfillfull');
  expect(fullLevel(80, ratios)).toBe('full');
  expect(fullLevel(99, undefined)).toBeUndefined();
});

test('an id without a daemon is not down', () => {
  expect(osdState(osd(1, { exists: false, up: false, in: false })).role).toBe('stopped');
  expect(osdState(osd(1, { up: false })).role).toBe('error');
});

test('a large hierarchy starts closed at its hosts', () => {
  const model = crushModel(buckets, [0, 1, 2, 3, 4, 5].map((id) => osd(id)));
  expect([...startOpen(model)].sort()).toEqual(['b-1', 'b-2', 'b-3']);
  expect([...startOpen(model, 3)]).toEqual(['b-1']);
});

test('a search keeps each hit with the way to it', () => {
  const model = crushModel(buckets, [0, 1, 2, 3, 4, 5].map((id) => osd(id)));
  const one = searchNodes(model.roots, (node) => node.name === 'osd.4');
  expect(one.nodes[0]!.children.map((host) => [host.name, host.children.map((child) => child.name)])).toEqual([['hostB', ['osd.4']]]);
  expect([...one.open].sort()).toEqual(['b-1', 'b-3']);
  // A bucket that is a hit keeps everything below it, and stays closed.
  const host = searchNodes(model.roots, (node) => node.name === 'hostA');
  expect(host.nodes[0]!.children[0]!.children).toHaveLength(4);
  expect([...host.open]).toEqual(['b-1']);
  expect(searchNodes(model.roots, () => false).nodes).toEqual([]);
});
