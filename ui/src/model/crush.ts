import type { StatusRole } from '@omniviewdev/kit';

import { absentWord, agedState, isStale, type BucketBody, type FullLevel, type OSDBody, type Ratios, type RuleBody } from '../ceph';

/** One row of the CRUSH hierarchy: a bucket with everything below it, or an OSD. */
export type CrushNode = {
  /** `b-3` for a bucket, `o7` for an OSD: unique in the hierarchy. */
  readonly key: string;
  readonly name: string;
  /** The bucket type, or `osd`. */
  readonly type: string;
  readonly bucket?: BucketBody;
  readonly osd?: OSDBody;
  readonly children: readonly CrushNode[];
  /** The names from the root to the parent. */
  readonly path: readonly string[];
  /** The OSDs at or below the node. */
  readonly osds: readonly OSDBody[];
  /** The CRUSH weight, in TiB. */
  readonly weight: number | undefined;
  /** The size and the use of the OSDs below, in KiB, over those that report both. */
  readonly kb: number;
  readonly kbUsed: number;
  /** How many of the OSDs report their use. */
  readonly measured: number;
};

export type CrushModel = {
  readonly roots: readonly CrushNode[];
  readonly byKey: ReadonlyMap<string, CrushNode>;
  readonly bucketByName: ReadonlyMap<string, CrushNode>;
  readonly osdById: ReadonlyMap<number, CrushNode>;
  /** The bucket types in use, the lowest first (`shelf`, `host`, `rack`, `root`). */
  readonly types: readonly string[];
};

export const bucketKey = (id: number): string => `b${id}`;
export const osdKey = (id: number): string => `o${id}`;

/** The node that stands for the OSDs that no bucket holds. */
export const OUTSIDE = 'outside';

const byName = new Intl.Collator('en', { numeric: true }).compare;

function gathered(children: readonly CrushNode[]) {
  const osds: OSDBody[] = [];
  let kb = 0;
  let kbUsed = 0;
  let measured = 0;
  for (const child of children) {
    for (const osd of child.osds) osds.push(osd);
    kb += child.kb;
    kbUsed += child.kbUsed;
    measured += child.measured;
  }
  return { osds, kb, kbUsed, measured };
}

function osdNode(osd: OSDBody, path: readonly string[]): CrushNode {
  const known = osd.kb !== undefined && osd.kb_used !== undefined;
  return {
    key: osdKey(osd.id), name: osd.name, type: 'osd', osd, children: [], path, osds: [osd], weight: osd.crush_weight,
    kb: known ? osd.kb! : 0, kbUsed: known ? osd.kb_used! : 0, measured: known ? 1 : 0,
  };
}

/** The hierarchy of a cluster from its buckets and OSDs. A bucket that names one the records lack leaves it out; one that would hold itself is drawn once. */
export function crushModel(buckets: readonly BucketBody[], osds: readonly OSDBody[]): CrushModel {
  const bucketOf = new Map(buckets.map((bucket) => [bucket.id, bucket]));
  const osdOf = new Map(osds.map((osd) => [osd.id, osd]));
  const byKey = new Map<string, CrushNode>();
  const bucketByName = new Map<string, CrushNode>();
  const osdById = new Map<number, CrushNode>();
  const height = new Map<string, number>();
  const visiting = new Set<number>();

  const build = (bucket: BucketBody, path: readonly string[]): CrushNode => {
    visiting.add(bucket.id);
    const below = [...path, bucket.name];
    const children: CrushNode[] = [];
    for (const id of bucket.children) {
      if (id >= 0) {
        const osd = osdOf.get(id);
        if (osd === undefined || osdById.has(id)) continue;
        const node = osdNode(osd, below);
        osdById.set(id, node);
        byKey.set(node.key, node);
        children.push(node);
      } else {
        const child = bucketOf.get(id);
        if (child !== undefined && !visiting.has(id) && !byKey.has(bucketKey(id))) children.push(build(child, below));
      }
    }
    children.sort((a, b) => byName(a.name, b.name));
    visiting.delete(bucket.id);
    const node: CrushNode = { key: bucketKey(bucket.id), name: bucket.name, type: bucket.type, bucket, children, path, weight: bucket.weight, ...gathered(children) };
    byKey.set(node.key, node);
    bucketByName.set(node.name, node);
    const tall = 1 + Math.max(0, ...children.map((child) => (child.osd === undefined ? (height.get(child.type) ?? 0) : 0)));
    height.set(node.type, Math.max(height.get(node.type) ?? 0, tall));
    return node;
  };

  const roots = buckets.filter((bucket) => bucket.parent === undefined || !bucketOf.has(bucket.parent)).map((bucket) => build(bucket, []));
  const outside = osds.filter((osd) => !osdById.has(osd.id));
  if (outside.length > 0) {
    const children = outside.map((osd) => {
      const node = osdNode(osd, []);
      osdById.set(osd.id, node);
      byKey.set(node.key, node);
      return node;
    });
    const node: CrushNode = { key: OUTSIDE, name: 'Outside the CRUSH map', type: 'none', children, path: [], weight: undefined, ...gathered(children) };
    byKey.set(OUTSIDE, node);
    roots.push(node);
  }
  const types = [...height].sort((a, b) => a[1] - b[1]).map(([type]) => type);
  return { roots, byKey, bucketByName, osdById, types };
}

/** The use of a node in percent, or undefined while no OSD below it reported it. */
export const usedPercent = (node: CrushNode): number | undefined => (node.kb > 0 ? (100 * node.kbUsed) / node.kb : undefined);

/** Why no OSD below a node says its use, in one word: denied, not offered, not read or not reported. */
export const noUseWord = (node: CrushNode): string => absentWord(node.osds[0], 'usage') ?? 'Not reported';

/** The highest full ratio a use passes. */
export function fullLevel(percent: number | undefined, ratios: Ratios | undefined): FullLevel | undefined {
  if (percent === undefined || ratios === undefined) return undefined;
  const used = percent / 100;
  return used >= ratios.full ? 'full' : used >= ratios.backfillfull ? 'backfillfull' : used >= ratios.nearfull ? 'nearfull' : undefined;
}

export const LEVEL_WORDS: Readonly<Record<FullLevel, string>> = { nearfull: 'near full', backfillfull: 'too full to receive data', full: 'full' };

type OSDFlags = Pick<OSDBody, 'up' | 'in' | 'exists' | 'destroyed'>;

function flagsState(osd: OSDFlags): { readonly label: string; readonly role: StatusRole } {
  if (osd.destroyed) return { label: 'destroyed', role: 'stopped' };
  if (!osd.exists) return { label: 'not in the OSD map', role: 'stopped' };
  if (osd.up) return osd.in ? { label: 'up, in', role: 'healthy' } : { label: 'up, out', role: 'attention' };
  return osd.in ? { label: 'down, in', role: 'error' } : { label: 'down, out', role: 'error' };
}

/** What an OSD is doing, in words and as a role. `up, in` is the only healthy state, and only from an OSD map that is not old. */
export const osdState = (osd: OSDFlags & Pick<OSDBody, 'unread'>): { readonly label: string; readonly role: StatusRole } => agedState(flagsState(osd), isStale(osd, 'osdmap'));

const STATE_ORDER = ['down, in', 'down, out', 'up, out', 'destroyed', 'not in the OSD map', 'up, in'];
/** The place of the state in a list: what needs a person first. */
export const osdStateOrder = (osd: OSDFlags): number => STATE_ORDER.indexOf(flagsState(osd).label);

/** What the OSDs below a bucket are doing. "All up" needs OSDs, and each of them in the OSD map. */
export function membersState(osds: readonly OSDBody[]): { readonly label: string; readonly role: 'healthy' | 'error' | 'stopped' | 'info' } {
  const down = osds.filter((osd) => osd.exists && !osd.up).length;
  const gone = osds.filter((osd) => !osd.exists).length;
  const state = osds.length === 0 ? ({ label: 'no OSD', role: 'stopped' } as const) : down > 0 ? ({ label: `${down} down`, role: 'error' } as const) : gone > 0 ? ({ label: `${gone} not in the OSD map`, role: 'stopped' } as const) : ({ label: 'all up', role: 'healthy' } as const);
  return agedState<{ readonly label: string; readonly role: 'healthy' | 'error' | 'stopped' | 'info' }>(state, osds.some((osd) => isStale(osd, 'osdmap')));
}

export const osdIsWell = (osd: OSDBody): boolean => osd.exists && osd.up && osd.in && !osd.destroyed;

/** The device classes below a node, sorted. */
export const classesOf = (node: CrushNode): readonly string[] => [...new Set(node.osds.map((osd) => osd.class ?? ''))].filter((name) => name !== '').sort();

export type RuleTake = { readonly root: string; readonly class: string | undefined };

/** The places a rule starts at, from its steps (`take default class ssd`). */
export function takesOf(rule: Pick<RuleBody, 'steps'>): readonly RuleTake[] {
  return rule.steps.flatMap((step) => {
    const words = step.split(' ');
    return words[0] === 'take' && words[1] !== undefined ? [{ root: words[1], class: words[2] === 'class' ? words[3] : undefined }] : [];
  });
}

/** The levels a rule spreads over, in the order of its steps (`choose indep 3 type rack`, `chooseleaf indep 2 type host`). */
export const domainsOf = (rule: Pick<RuleBody, 'steps'>): readonly string[] =>
  rule.steps.flatMap((step) => {
    const type = /^choose(?:leaf)?\b.* type (\S+)$/.exec(step)?.[1];
    return type === undefined ? [] : [type];
  });

/** What a rule does, one sentence for each step. A step this function does not know is shown as Ceph writes it. */
export function stepWords(step: string): string {
  const take = /^take (\S+)(?: class (\S+))?$/.exec(step);
  if (take !== null) return take[2] === undefined ? `Start at ${take[1]}` : `Start at ${take[1]} and use only its ${take[2]} OSDs`;
  const choose = /^(choose|chooseleaf)(?: \S+)? (-?\d+) type (\S+)$/.exec(step);
  if (choose !== null) {
    const [, verb, count, type] = choose;
    const n = Number(count);
    const what = type === 'osd' ? 'OSD' : type!;
    const many = n === 0 ? `a different ${what} for each copy` : n === 1 ? `one ${what}` : n > 0 ? `${n} different ${what}s` : `a different ${what} for each copy but ${-n}`;
    return `Choose ${many}${verb === 'chooseleaf' && type !== 'osd' ? `, and one OSD in ${n === 1 ? 'it' : 'each'}` : ''}`;
  }
  if (step === 'emit') return 'Use the OSDs that were chosen';
  return step;
}

/** What a rule can use of a hierarchy. */
export type RuleReach = {
  readonly osds: ReadonlySet<number>;
  /** The keys of the OSDs and of every bucket above them. */
  readonly keys: ReadonlySet<string>;
  /** The starting points the hierarchy does not have. */
  readonly missing: readonly string[];
};

/** An OSD can receive data when it exists, is in and has a CRUSH weight. */
const usable = (osd: OSDBody): boolean => osd.exists && osd.in && !osd.destroyed && (osd.crush_weight ?? 0) > 0;

export function reachOf(rule: Pick<RuleBody, 'steps'>, model: CrushModel): RuleReach {
  const osds = new Set<number>();
  const keys = new Set<string>();
  const missing: string[] = [];
  for (const take of takesOf(rule)) {
    const single = /^osd\.(\d+)$/.exec(take.root)?.[1];
    const start = model.bucketByName.get(take.root) ?? (single === undefined ? undefined : model.osdById.get(Number(single)));
    if (start === undefined) {
      missing.push(take.root);
      continue;
    }
    for (const osd of start.osds) {
      if (!usable(osd) || (take.class !== undefined && osd.class !== take.class)) continue;
      osds.add(osd.id);
      const node = model.osdById.get(osd.id);
      if (node === undefined) continue;
      keys.add(node.key);
      for (const name of node.path) {
        const above = model.bucketByName.get(name);
        if (above !== undefined) keys.add(above.key);
      }
    }
  }
  return { osds, keys, missing };
}

/** The name of the ancestor of a type, or of the OSD itself for `osd`. */
export function ancestorOf(model: CrushModel, osd: number, type: string): string | undefined {
  const node = model.osdById.get(osd);
  if (node === undefined) return undefined;
  if (type === 'osd') return node.name;
  return node.path.findLast((name) => model.bucketByName.get(name)?.type === type);
}

/** How many different buckets of a type hold the OSDs. */
export function distinctOf(model: CrushModel, osds: Iterable<number>, type: string): number {
  const names = new Set<string>();
  for (const osd of osds) {
    const name = ancestorOf(model, osd, type);
    if (name !== undefined) names.add(name);
  }
  return names.size;
}

/** The groups that are open when the hierarchy is first shown: everything in a small cluster, down to the level above the lowest buckets in a large one. */
export function startOpen(model: CrushModel, limit = 60): ReadonlySet<string> {
  const open = new Set<string>();
  const small = model.osdById.size <= limit;
  const visit = (node: CrushNode): void => {
    if (node.children.length === 0) return;
    if (!small && node.children.some((child) => child.osd !== undefined)) return;
    if (!small && node.type === 'host') return;
    open.add(node.key);
    node.children.forEach(visit);
  };
  model.roots.forEach(visit);
  return open;
}

/** The part of a hierarchy that a search leaves: each hit with everything below it, and the buckets above it, which `open` names. */
export function searchNodes(roots: readonly CrushNode[], matches: (node: CrushNode) => boolean): { readonly nodes: readonly CrushNode[]; readonly open: ReadonlySet<string> } {
  const open = new Set<string>();
  const visit = (node: CrushNode): CrushNode | undefined => {
    const children = node.children.map(visit).filter((child) => child !== undefined);
    if (children.length > 0) open.add(node.key);
    if (matches(node)) return node;
    return children.length === 0 ? undefined : { ...node, children };
  };
  return { nodes: roots.map(visit).filter((node) => node !== undefined), open };
}
