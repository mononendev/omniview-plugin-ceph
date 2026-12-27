import type { StatusRole } from '@omniviewdev/kit';

/** The state of a part of the cluster that the backend reads on its own (`cluster.State`). */
export type PartState = 'ok' | 'denied' | 'unsupported' | 'stale' | 'failed';

export type PartBody = {
  readonly part: string;
  readonly state: PartState;
  /** When the data that is shown was read. Absent when there is none. */
  readonly data_at?: string;
  readonly cause?: string;
  readonly detail?: string;
  /** The commands of the part, as the fixed table names them. */
  readonly commands: readonly string[];
};

export type HealthCheck = {
  readonly code: string;
  readonly severity: string;
  readonly message: string;
  readonly muted: boolean;
  readonly details?: readonly string[];
};

type Rates = {
  readonly read_bytes_sec?: number;
  readonly write_bytes_sec?: number;
  readonly read_ops_sec?: number;
  readonly write_ops_sec?: number;
};

/** The body of the cluster record (`clusterBody` in `pkg/plugin/bodies.go`). A member that is absent was not read. */
export type ClusterBody = {
  readonly fsid: string;
  readonly release: { readonly major: number; readonly name: string; readonly mixed: boolean };
  readonly connection: { readonly state: 'ok' | 'lost' | 'mismatch'; readonly since?: string };
  readonly flags: readonly string[];
  readonly health?: { readonly status: string; readonly checks: readonly HealthCheck[] };
  readonly capacity?: { readonly total_bytes?: number; readonly used_bytes?: number; readonly avail_bytes?: number };
  readonly io?: { readonly client: Rates };
  readonly counts: {
    readonly osds?: { readonly total: number; readonly up: number; readonly in: number };
    readonly pools?: number;
    readonly problem_pgs?: { readonly total: number; readonly truncated: boolean };
    readonly mons?: { readonly total: number; readonly in_quorum?: number };
  };
  readonly parts: readonly PartBody[];
};

/** The body of a record as a cluster, or undefined for a body that is not one. */
export function clusterOf(body: unknown): ClusterBody | undefined {
  if (typeof body !== 'object' || body === null || Array.isArray(body)) return undefined;
  const candidate = body as Partial<ClusterBody>;
  return typeof candidate.fsid === 'string' && Array.isArray(candidate.parts) && typeof candidate.counts === 'object' ? (candidate as ClusterBody) : undefined;
}

const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB', 'EiB'] as const;

/** A size in bytes in the largest binary unit that keeps it under 1024, as Ceph writes sizes. */
export function formatBytes(bytes: number): string {
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < UNITS.length - 1) {
    value /= 1024;
    unit += 1;
  }
  return `${unit === 0 ? value : value.toFixed(value < 10 ? 2 : 1)} ${UNITS[unit]}`;
}

/** What a rate says, or that the cluster did not report one: no value is not zero. */
export const rateWords = (value: number | undefined, unit: 'bytes' | 'ops'): string =>
  value === undefined ? 'Not reported' : unit === 'bytes' ? `${formatBytes(value)}/s` : `${value} ops/s`;

export const PART_ROLE: Readonly<Record<PartState, StatusRole>> = { ok: 'healthy', stale: 'attention', failed: 'error', denied: 'error', unsupported: 'stopped' };

export const PART_LABEL: Readonly<Record<PartState, string>> = { ok: 'Read', stale: 'Stale', failed: 'Not read', denied: 'Denied', unsupported: 'Not offered' };

/** The parts that are not fresh, in the order the backend lists them. */
export const unreadParts = (cluster: ClusterBody): readonly PartBody[] => cluster.parts.filter((part) => part.state !== 'ok');

/** Why a part is not fresh, in words: what was refused, what is missing, or when the data is from. */
export function partWords(part: PartBody): string {
  const commands = part.commands.length === 0 ? '' : ` (${part.commands.join(', ')})`;
  switch (part.state) {
    case 'denied':
      return `The cluster refused the commands${commands}.`;
    case 'unsupported':
      return `This cluster does not offer the commands${commands}.`;
    case 'stale': {
      const at = part.data_at === undefined ? Number.NaN : Date.parse(part.data_at);
      return Number.isNaN(at) ? 'The last read failed.' : `The last read failed. The data is from ${new Date(at).toISOString()}.`;
    }
    default:
      return `Not read yet${commands}.`;
  }
}
