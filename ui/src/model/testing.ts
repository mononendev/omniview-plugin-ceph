import type { BucketBody, OSDBody, PoolBody, PoolLoss, PoolSurvival, Protection } from '../ceph';

// Records for the tests of the models: two hosts under one root, the first with four OSDs and the second with two.

export const osd = (id: number, over: Partial<OSDBody> = {}): OSDBody => ({
  id, name: `osd.${id}`, class: 'hdd', up: true, in: true, exists: true, destroyed: false, status: 'up', crush_weight: 1, kb: 1000, kb_used: 100, utilization: 10, ...over,
});

const bucket = (id: number, name: string, type: string, children: readonly number[], parent?: number): BucketBody => ({ id, name, type, alg: 'straw2', weight: children.length, children, ...(parent === undefined ? {} : { parent }) });

export const buckets: readonly BucketBody[] = [bucket(-1, 'default', 'root', [-2, -3]), bucket(-2, 'hostA', 'host', [0, 1, 2, 3], -1), bucket(-3, 'hostB', 'host', [4, 5], -1)];

export const level = (name: string, over: Partial<Protection> = {}): Protection => ({
  kind: 'crush', name, groups: 2, min_distinct_groups: 2, spread: [{ groups: 2, pgs: 32 }], verdict: 'survives', pgs: 32, pgs_lose_availability: 0, pgs_lose_data: 0, examples: [], already_unavailable: 0, already_no_data: 0,
  uncertain: 0, approximate: false, ...over,
});

export const survival = (protections: readonly Protection[], over: Partial<PoolSurvival> = {}): PoolSurvival => ({ pool: 1, name: 'vm', type: 'replicated', size: 2, min_size: 1, reliability: 'verified', protections, ...over });

export const pool = (over: Partial<PoolBody> = {}): PoolBody => ({ id: 1, name: 'vm', type: 'replicated', size: 3, min_size: 2, pg_num: 32, pgp_num: 32, crush_rule: 0, applications: ['rbd'], flags: [], ...over });

export const loss = (over: Partial<PoolLoss> = {}): PoolLoss => ({
  pool: 1, name: 'vm', type: 'replicated', size: 3, min_size: 2, verdict: 'survives', pgs: 32, pgs_affected: 0, pgs_continue: 32, pgs_lose_availability: 0, pgs_lose_data: 0, already_unavailable: 0, already_no_data: 0, uncertain: 0, uncertain_all_lost: 0,
  examples: [], reliability: 'verified', approximate: false, ...over,
});
