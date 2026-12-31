import type { StatusRole } from '@omniviewdev/kit';

/** The state of a part of the cluster that the backend reads on its own (`cluster.State`). */
export type PartState =
  | 'ok'
  /** Never asked for so far, which is no failure. With a cause it cannot be asked for now. */
  | 'pending'
  /** Asked for, and there is no data. */
  | 'failed'
  /** The last read did not succeed: the data is that of `data_at`. */
  | 'stale'
  | 'denied'
  | 'unsupported';

export type PartBody = {
  readonly part: string;
  readonly state: PartState;
  /** When the data that is shown was read. Absent for a part that is `ok`, and when there is none. */
  readonly data_at?: string;
  readonly cause?: string;
  readonly detail?: string;
  /** Set by the page and never by the backend: the part waits too long for its new data (`useLateParts`). */
  readonly late?: true;
  /** The commands of the part, as the fixed table names them. */
  readonly commands: readonly string[];
};

/** Whether the cluster answers. `since` is there for every state but `ok`. */
export type ClusterConnection = { readonly state: 'ok' | 'lost' | 'mismatch' | 'no_quorum' | 'no_answer'; readonly since?: string; readonly busy?: boolean };

/** From which data an answer was computed. */
export type AnswerData = {
  /** The time of the snapshot, and the oldest time at which a part of it that the answer uses was read. */
  readonly at: string;
  readonly oldest_at?: string;
  readonly connection: ClusterConnection;
  /** A part that the answer uses is not fresh, or the cluster does not answer. */
  readonly stale: boolean;
  /** The parts that the answer was computed from. */
  readonly parts: readonly string[];
  /** Set by the page and never by the backend: the answer waits too long for being computed anew. */
  readonly late?: true;
};
type Dated = { readonly data?: AnswerData };

export type HealthCheck = {
  readonly code: string;
  readonly severity: string;
  readonly message: string;
  readonly muted: boolean;
  readonly details?: readonly string[];
};

export type Rates = {
  readonly read_bytes_sec?: number;
  readonly write_bytes_sec?: number;
  readonly read_ops_sec?: number;
  readonly write_ops_sec?: number;
};

export type RecoveryRates = { readonly bytes_sec?: number; readonly objects_sec?: number; readonly keys_sec?: number };

export type Ratios = { readonly nearfull: number; readonly backfillfull: number; readonly full: number };

export type ClassCapacity = { readonly class: string; readonly total_bytes?: number; readonly used_bytes?: number; readonly avail_bytes?: number };

/** How the commands reach the cluster: over SSH, or in the toolbox pod of a Rook cluster (`transportBody` in `pkg/plugin/bodies.go`). */
export type ClusterTransport = {
  /** `kubernetes`: the toolbox pod of a Rook cluster, through the Kubernetes API; `node` is then the pod. */
  readonly via?: 'ssh' | 'kubernetes';
  /** The kubeconfig of a Rook cluster does not check the certificate of the API server (`insecure-skip-tls-verify`). */
  readonly insecure_tls?: boolean;
  /** The node that runs ceph, or the one that was tried last. */
  readonly node: string;
  readonly state: 'connected' | 'failed' | 'lost';
  readonly since: string;
  readonly failure?: { readonly class: string; readonly title: string; readonly message: string; readonly suggestion?: string };
  /** The fsid that the node reached, when it is not that of the connection. */
  readonly wrong_cluster?: string;
  /** Every node, in the order in which they are tried. */
  readonly nodes?: readonly string[];
  /** The nodes that were tried before the present one and did not answer. */
  readonly passed?: ReadonlyArray<{ readonly node: string; readonly title: string; readonly message: string }>;
};

/** The body of the cluster record (`clusterBody` in `pkg/plugin/bodies.go`). A member that is absent was not read. */
export type ClusterBody = {
  readonly fsid: string;
  readonly release: { readonly major: number; readonly name: string; readonly mixed: boolean };
  /** The time of the snapshot, to the minute. The record of a quiet cluster changes no more often than that. */
  readonly data_as_of?: string;
  readonly connection: ClusterConnection;
  readonly manager?: { readonly state: 'ok' | 'none' | 'unknown'; readonly since?: string };
  readonly flags: readonly string[];
  readonly ratios?: Ratios;
  readonly health?: { readonly status: string; readonly checks: readonly HealthCheck[] };
  readonly capacity?: { readonly total_bytes?: number; readonly used_bytes?: number; readonly avail_bytes?: number; readonly data_bytes?: number; readonly by_class?: readonly ClassCapacity[] };
  readonly io?: { readonly client: Rates };
  readonly recovery?: {
    readonly degraded_ratio?: number;
    readonly degraded_objects?: number;
    readonly misplaced_ratio?: number;
    readonly misplaced_objects?: number;
    readonly unfound_objects?: number;
    readonly rates: RecoveryRates;
    readonly events: ReadonlyArray<{ readonly id: string; readonly message: string; readonly progress: number }>;
  };
  readonly pg_states?: ReadonlyArray<{ readonly state: string; readonly count: number }>;
  readonly counts: {
    readonly osds?: { readonly total: number; readonly up: number; readonly in: number };
    readonly pools?: number;
    readonly problem_pgs?: { readonly total: number; readonly truncated: boolean };
    readonly mons?: { readonly total: number; readonly in_quorum?: number };
    readonly mgrs?: number;
  };
  /** Absent when the commands do not go over SSH. */
  readonly transport?: ClusterTransport;
  /** The connection offers the guarded changes (`changes: true` in its entry of the cluster file). */
  readonly changes?: boolean;
  readonly parts: readonly PartBody[];
  /** Set by the page and never by the backend: the cluster has kept changing for some minutes, so there is always newer data on its way. */
  readonly restless?: true;
};

/** A part that fills a record and is not fresh. */
export type Unread = { readonly part: string; readonly state: PartState; readonly data_at?: string; readonly cause?: string; readonly late?: true };
type Observed = { readonly unread?: readonly Unread[] };

export type OSDBody = Observed & {
  readonly id: number;
  readonly name: string;
  readonly host?: string;
  readonly class?: string;
  readonly exists: boolean;
  readonly up: boolean;
  readonly in: boolean;
  readonly destroyed: boolean;
  readonly status: string;
  readonly crush_weight?: number;
  readonly reweight?: number;
  readonly primary_affinity?: number;
  readonly kb?: number;
  readonly kb_used?: number;
  readonly kb_avail?: number;
  readonly kb_used_omap?: number;
  readonly kb_used_meta?: number;
  readonly utilization?: number;
  readonly pgs?: number;
  readonly hostname?: string;
  readonly version?: string;
  readonly objectstore?: string;
  readonly rotational?: boolean;
  readonly devices?: readonly string[];
  readonly device_ids?: readonly string[];
  readonly dedicated_db?: boolean;
  readonly bdev_bytes?: number;
};

export type PoolBody = Observed & {
  readonly id: number;
  readonly name: string;
  readonly type: string;
  readonly size: number;
  readonly min_size: number;
  readonly crush_rule: number;
  readonly rule_name?: string;
  readonly pg_num: number;
  readonly pgp_num: number;
  readonly pg_num_target?: number;
  readonly flags: readonly string[];
  readonly applications: readonly string[];
  readonly ec_profile?: string;
  readonly k?: number;
  readonly m?: number;
  readonly autoscale_mode?: string;
  readonly quota_max_bytes?: number;
  readonly quota_max_objects?: number;
  readonly stored?: number;
  readonly objects?: number;
  readonly used?: number;
  /** A fraction. */
  readonly percent_used?: number;
  readonly max_avail?: number;
  readonly io?: Rates;
  readonly recovery?: RecoveryRates;
  readonly autoscale?: {
    readonly pg_num_ideal?: number;
    readonly pg_num_final?: number;
    readonly would_adjust?: boolean;
    readonly bulk?: boolean;
    readonly target_ratio?: number;
    readonly target_bytes?: number;
  };
};

export type BucketBody = Observed & {
  readonly id: number;
  readonly name: string;
  readonly type: string;
  readonly parent?: number;
  readonly children: readonly number[];
  readonly weight: number;
  readonly alg: string;
};

export type RuleBody = Observed & {
  readonly id: number;
  readonly name: string;
  readonly type: string;
  readonly root?: string;
  readonly class?: string;
  readonly failure_domain?: string;
  readonly steps: readonly string[];
};

export type PGBody = Observed & {
  readonly id: string;
  readonly pool: number;
  readonly state: string;
  readonly up: readonly number[];
  readonly acting: readonly number[];
  readonly up_primary: number;
  readonly acting_primary: number;
};

export type MonBody = Observed & { readonly name: string; readonly rank: number; readonly addrs: readonly string[]; readonly in_quorum?: boolean };
export type MgrBody = Observed & { readonly name: string; readonly active: boolean };
export type MDSBody = Observed & { readonly name: string; readonly filesystem?: string; readonly rank: number; readonly state: string };
export type FilesystemBody = Observed & {
  readonly name: string;
  readonly id: number;
  readonly metadata_pool: number;
  readonly data_pools: readonly number[];
  readonly max_mds: number;
  readonly failed: readonly number[];
  readonly damaged: readonly number[];
};

/** The id that stands for a missing chunk in the set of a placement group (`cephcmd.NoOSD`). */
export const NO_OSD = 0x7fffffff;

// ---- answers of the read actions (`pkg/analysis`) ----

export type Reliability = 'verified' | 'unverified' | 'unreliable';
export type PlacementCheck = { readonly reliability: Reliability; readonly reason?: string; readonly epoch: number; readonly compared: number; readonly differ: number };

export type NextAction = {
  readonly id: string;
  readonly severity: 'error' | 'warning' | 'info';
  readonly title: string;
  readonly reason: string;
  readonly evidence: readonly string[];
  readonly commands: readonly string[];
  readonly subjects: readonly string[];
  readonly muted: boolean;
  readonly truncated: boolean;
  /** A risk of the design that a person can accept, with a sentence for each scope. Absent for every fault. */
  readonly accept?: { readonly scopes: readonly { readonly scope: string; readonly label: string; readonly sentence: string }[] };
  /** A person accepted it, and it is shown again: why. */
  readonly back?: { readonly key: string; readonly at: string; readonly reason: string };
};
/** An acceptance of a risk of the design (`analysis.AcceptedView`). */
export type AcceptedRisk = {
  readonly key: string;
  readonly at: string;
  readonly note?: string;
  readonly sentence: string;
  /** The titles of the next actions that it hides now. */
  readonly hides: readonly string[];
  readonly new_pools: readonly string[];
};
export type NextActions = Dated & { readonly actions: readonly NextAction[]; readonly accepted: readonly AcceptedRisk[]; readonly accepted_file?: string; readonly accepted_problem?: string };

/** `uncertain`: no placement group of which the state is sure is hurt, but there are others. */
/** `may_lose_data` only in the simulator's permanent mode: no PG is shown to lose its data, but some can (what a pull calls `maybe_last`); it ranks above `io_stops`. */
export type Verdict = 'survives' | 'uncertain' | 'io_stops' | 'may_lose_data' | 'data_lost';

export type Protection = {
  readonly kind: 'crush' | 'physical';
  readonly name: string;
  readonly groups: number;
  readonly min_distinct_groups: number;
  readonly spread: ReadonlyArray<{ readonly groups: number; readonly pgs: number }>;
  /** Also `uncertain` when `error` says why nothing was computed. */
  readonly verdict: Verdict;
  readonly worst_group?: string;
  readonly pgs: number;
  readonly pgs_lose_availability: number;
  readonly pgs_lose_data: number;
  readonly examples: readonly string[];
  readonly already_unavailable: number;
  readonly already_no_data: number;
  /** Placement groups for which it is not certain what the loss does, and why for the first of them. */
  readonly uncertain: number;
  readonly uncertain_reason?: string;
  /** Why it cannot be told whether I/O goes on. */
  readonly availability_error?: string;
  readonly approximate: boolean;
  readonly approximate_reason?: string;
  readonly error?: string;
};

export type PoolSurvival = {
  readonly pool: number;
  readonly name: string;
  readonly type: string;
  readonly size: number;
  readonly min_size: number;
  readonly rule?: string;
  readonly rule_domain?: string;
  readonly reliability: Reliability;
  readonly error?: string;
  readonly protections: readonly Protection[];
};
/** `io_stopped` says that the pause flags stop client I/O now, and names them. */
type Pausable = { readonly io_stopped?: string };
export type Survival = Dated & Pausable & { readonly check: PlacementCheck; readonly pools: readonly PoolSurvival[] };

export type Reason = { readonly code: string; readonly text: string; readonly evidence: readonly string[] };

export type OSDExplanation = Dated & {
  readonly osd: OSDBody;
  readonly location: readonly string[];
  readonly state: string;
  readonly why: readonly Reason[];
  readonly findings: ReadonlyArray<{ readonly kind: string; readonly utilization: number; readonly reasons: readonly Reason[] }>;
  readonly pools: ReadonlyArray<{ readonly pool: number; readonly name: string; readonly pgs: number; readonly primary: number }>;
  readonly problems: ReadonlyArray<{ readonly cause: string; readonly title: string; readonly count: number; readonly examples: readonly string[] }>;
  readonly actions: readonly NextAction[];
  readonly devices: ReadonlyArray<{ readonly id: string; readonly life_expectancy_min?: string; readonly life_expectancy_max?: string; readonly wear_level?: number }>;
  readonly config: {
    readonly state: PartState;
    readonly cause?: string;
    readonly options: ReadonlyArray<{
      readonly name: string;
      readonly section: string;
      readonly mask?: string;
      readonly value?: string;
      readonly value_hidden: boolean;
      readonly secret: boolean;
      readonly runtime_updatable?: boolean;
      readonly overridden: boolean;
      readonly unclear: boolean;
    }>;
    readonly truncated: boolean;
  };
};

export type Copy = { readonly position: number; readonly osd: number; readonly host?: string; readonly path: readonly string[]; readonly primary: boolean };
export type Location = Dated & {
  readonly pool: number;
  readonly pool_name: string;
  readonly pg: string;
  readonly crush: readonly Copy[];
  readonly up: readonly Copy[];
  readonly acting: readonly Copy[];
  readonly epoch: number;
  readonly reliability: Reliability;
  readonly cluster_state?: string;
  /** OSDs that the cluster does not have, but on whose reweight the placement depends. */
  readonly assumed: readonly number[];
};

export type PoolPlacement = Dated & {
  readonly pool: number;
  readonly name: string;
  readonly pgs: number;
  readonly source: 'cluster' | 'computed';
  readonly reliability: Reliability;
  readonly osds: ReadonlyArray<{ readonly osd: number; readonly pgs: number; readonly primary: number }>;
  /** How many OSDs hold the pool, and that `osds` has only the first of them. */
  readonly total_osds: number;
  readonly truncated: boolean;
};

export type LossMode = 'outage' | 'permanent';
export type FullLevel = 'nearfull' | 'backfillfull' | 'full';

export type PoolLoss = {
  readonly pool: number;
  readonly name: string;
  readonly type: string;
  readonly size: number;
  readonly min_size: number;
  /** Also `uncertain` when `error` says why nothing was computed. */
  readonly verdict: Verdict;
  readonly pgs: number;
  readonly pgs_affected: number;
  readonly pgs_continue: number;
  readonly pgs_lose_availability: number;
  readonly pgs_lose_data: number;
  readonly already_unavailable: number;
  readonly already_no_data: number;
  /** Not clean, and can lose its data without the lost OSDs: what the pull verdict of the same OSDs calls `maybe_last` (too few copies or chunks by the sets shown, fewer than k acting members left so that objects written since Ceph last counted have too few copies, unfound objects, Ceph counting objects only on the lost OSDs while it has unfound objects or says another member misses none, copies that differ, not active, exactly k left while members may be incomplete). */
  readonly uncertain_all_lost: number;
  /** Permanent mode only: PGs of the pool that are not active, have unfound objects or have no current state, and may need a lost OSD their shown sets do not name, because a lost OSD is down (`osds`, sorted) or other OSDs may be on the disks (`osds` may then be empty). They stay in `uncertain`, not in `uncertain_all_lost`; the verdict is then never `survives`. */
  readonly down_may_need?: { readonly pgs: number; readonly osds: readonly number[] };
  /** PGs whose effect is not certain. The engine counts clean PGs; for the others the same judge as a pull decides where it can (data lost, I/O stops, or unharmed), and those are not counted here. */
  readonly uncertain: number;
  readonly uncertain_reason?: string;
  readonly availability_error?: string;
  readonly examples: readonly string[];
  readonly reliability: Reliability;
  readonly approximate: boolean;
  readonly approximate_reason?: string;
  readonly error?: string;
  readonly recovery?: {
    readonly pgs_short: number;
    readonly short_examples: readonly string[];
    readonly pgs_move: number;
    readonly bytes_move?: number;
    readonly blocked_osds: readonly number[];
    readonly blocked_more: boolean;
  };
};

export type OSDFill = {
  readonly osd: number;
  readonly host?: string;
  readonly class?: string;
  readonly before: number;
  readonly after: number;
  readonly level: FullLevel;
  readonly before_level?: FullLevel;
};

export type LossReport = Dated & Pausable & {
  readonly mode: LossMode;
  readonly check: PlacementCheck;
  readonly osds: number;
  readonly already_down: number;
  /** The request said that other OSDs than those counted may be on the lost disks: the result can be worse. */
  readonly other_osds_may_be_on_the_disks?: true;
  readonly verdict: Verdict;
  readonly pools: readonly PoolLoss[];
  readonly recovery?: {
    readonly pgs_move: number;
    readonly pgs_short: number;
    readonly bytes_move?: number;
    readonly osds: readonly OSDFill[];
    readonly truncated: boolean;
    readonly nearfull: number;
    readonly backfillfull: number;
    readonly full: number;
    /** Which placement groups get their copies back, or whether the OSDs have the room, is not exact; `notes` say why. */
    readonly approximate: boolean;
    readonly notes: readonly string[];
    /** The moved bytes and the fill of the OSDs are estimates. Which placement groups get their copies back does not depend on them. */
    readonly sizes_approximate: boolean;
    readonly sizes_approximate_reason?: string;
    /** The numbers here are those once every lost OSD is out. Ceph marks only `automatic` of the `in` that are in out by itself, and rebuilds nothing of the others until a person does it. */
    readonly mark_out: { readonly in: number; readonly automatic: number; readonly reasons: readonly string[]; readonly assumed: readonly string[] };
    readonly missing?: string;
  };
};

/** OSDs that fail together, such as the disks of a shelf: a group of the failure simulator. */
export type LossGroup = { readonly name: string; readonly osds: readonly number[] };

/** Whether the shelf views can read the hosts: `on`, or why not. */
export type BrokerState = 'on' | 'off' | 'not_bundled' | 'no_ssh';
export type SlotState = 'occupied' | 'empty' | 'no_os_device' | 'hidden' | 'unknown';
export type DeviceRole = 'data' | 'db' | 'wal';
/** What pulling a drive does to the data, worst first: `last_copy` (do not pull: `pgs` keep too few copies or chunks to read their data), `maybe_last` (it may hold the only copy), `stops_io` (do not pull now: `pgs` fall below min_size), `missing` (wait for recovery), `in_use` (no data is lost, `pgs` keep another copy and min_size), `elsewhere` (no PG has a copy on it), `unknown` (`reason`). Every verdict holds for that drive alone. */
export type PullVerdict = 'last_copy' | 'maybe_last' | 'stops_io' | 'missing' | 'in_use' | 'elsewhere' | 'unknown';
/** What pulling one drive does: the loss of every OSD on it (data, DB and WAL) at once. `osds`: those known to stop. */
/** Groups of a drive that waiting does not give their copies back: `down` the OSDs of the cause; `stays_in` why Ceph does not mark one of them out by itself; `room`: with them out the rule places every copy. */
export type CannotPlace = { readonly pgs: number; readonly down: readonly number[]; readonly stays_in?: string; readonly room?: true };

export type Pull = {
  readonly verdict: PullVerdict;
  readonly osds: readonly number[];
  /** Which OSDs use the drive is not completely known: the verdict covers only `osds`, and other OSDs may make it worse. Set for every verdict. */
  readonly partial?: true;
  readonly pgs?: number;
  /** With `last_copy` or `maybe_last`: PGs that also stop I/O. */
  readonly stops_io?: number;
  readonly reason?: string;
  /** With `maybe_last` when a scrub found copies that differ: `ceph pg repair <pgid>` for each such PG, at most 10; `reason` says how many more. */
  readonly repair?: readonly string[];
  /** OSDs not known to be on the drive whose assumed presence alone gives this verdict; for `osds` alone it would be better. */
  readonly assumed?: readonly number[];
  /** How many seconds ago the oldest data of the verdict were read, at the time of the verdict; also for data that count as current (Ceph reports a change only at its next status read, every few seconds). 0 when nothing was read. */
  readonly read_ago_s?: number;
  /** Ceph reports changes since the read, but none that takes an OSD down, up, in or out, raises a failure or makes more placement groups bad: the verdict stands as computed. */
  readonly changed_since_read?: true;
  /** On a verdict of missing copies: the rule cannot place every copy with the OSDs that are left, so waiting does not bring them back; `down` are the OSDs that would give it room. */
  readonly cannot_place?: CannotPlace;
};

/** One physical drive, named once in an answer and referred to by `ref`. Serial numbers and WWNs identify hardware: they are present only when the answer is `sensitive`. */
export type ShelfDrive = {
  readonly ref: string;
  readonly wwn?: string;
  readonly serial?: string;
  readonly vendor?: string;
  readonly model?: string;
  readonly transport?: string;
  readonly paths: ReadonlyArray<{ readonly host: string; readonly device: string }>;
};
export type SlotOSD = { readonly id: number; readonly role: DeviceRole; readonly up: boolean; readonly in: boolean; readonly class?: string; readonly utilization?: number };
export type ShelfSlot = {
  readonly id: string;
  readonly key: string;
  readonly number?: number;
  readonly label?: string;
  readonly state: SlotState;
  /** Why the slot is not known, or what its state means. */
  readonly reason?: string;
  readonly evidence?: 'enclosure' | 'two-readers-agree' | 'one-reader';
  /** The `ref` of the drive in an occupied slot, in the answer's `drives`. */
  readonly drive?: string;
  /** The slots of the same bay in the shelf's other numberings. */
  readonly same?: readonly string[];
  /** `osd`: `osds` use the drive; `none`: no OSD does, and every OSD not placed is proven elsewhere; `unknown`: `use_reason`. */
  readonly use?: 'osd' | 'none' | 'unknown';
  readonly use_reason?: string;
  readonly osds: readonly SlotOSD[];
  readonly hosts: readonly string[];
  /** In the shelf and OSD views, for a slot with a drive or state `no_os_device`. */
  readonly pull?: Pull;
};
export type Shelf = {
  readonly id: string;
  readonly name: string;
  readonly vendor?: string;
  readonly product?: string;
  readonly logical_id?: string;
  readonly hosts: readonly string[];
  readonly scale: string;
  readonly slot_count: number;
  /** The slots by state; a bay of two numberings counts in each. */
  readonly states: Readonly<Partial<Record<SlotState, number>>>;
  /** Absent in the overview: ask for the shelf (`{ shelf: id }`) for its slots. */
  readonly slots?: readonly ShelfSlot[];
  /** OSDs with a device in the shelf. */
  readonly osds: readonly number[];
  /** With the answer's `anywhere`, the other OSDs that may have a device in the shelf: losing it may lose them. */
  readonly unplaced: readonly number[];
  readonly notes: readonly string[];
  /** Set when the enclosure lists no slot and its drives are concluded from the RAID controller they share with it. */
  readonly controller?: ShelfController;
};
/** The drives that are counted as part of a shelf only because they sit behind the same RAID controller: the RAID driver gives no slot. */
export type ShelfController = {
  readonly host: string;
  readonly driver: string;
  /** How the membership was concluded, and that no slot is known. */
  readonly note: string;
  readonly drive_count: number;
  /** Absent in the overview. */
  readonly drives?: readonly BehindDrive[];
};
export type BehindDrive = {
  /** A `ref` in the answer's `drives`. */
  readonly drive: string;
  readonly device?: string;
  readonly use: 'osd' | 'none' | 'unknown';
  readonly use_reason?: string;
  readonly osds: readonly SlotOSD[];
  readonly pull?: Pull;
};
/** The start of a broker: `connecting`, `waiting` for another upload, `uploading` (bytes that arrived on the host), `verifying` or `starting`. */
export type ShelfUpload = { readonly phase: string; readonly sent: number; readonly total: number; readonly seconds_left?: number };
/** What a host holds of the broker, as the backend words it (`broker-kept`, `broker-remove`). `scope` is what a removal takes. */
export type KeptBroker = { readonly host: string; readonly state: string; readonly version?: string; readonly size?: number; readonly text: string; readonly removable: boolean; readonly used_by_others?: boolean };
export type ShelfHost = {
  readonly name: string;
  readonly node?: string;
  /** `read`, or why not: `reading` (the read goes on; the next answer uses it), `off`, `not_bundled`, `no_ssh`, `failed`, `not_read` or a broker state. */
  readonly state: string;
  readonly reason?: string;
  readonly fix?: string;
  readonly read_at?: string;
  readonly needs_retry?: boolean;
  readonly retry_at?: string;
  /** The broker on its way to the host while the host is still being read. `reason` says it in words. */
  readonly upload?: ShelfUpload;
  readonly partial?: boolean;
  readonly osds: readonly number[];
  readonly shelves: readonly string[];
  readonly drives: number;
  /** OSDs, of any host, with a device on a drive this host presents. */
  readonly behind: readonly number[];
  /** With the answer's `anywhere`, the OSDs not placed that may have a device on a drive this host presents. */
  readonly behind_unplaced: readonly number[];
};
/** One device of an OSD; `drive` is a `ref` in the answer's `drives`. */
export type OSDDevice = { readonly role: DeviceRole; readonly name: string; readonly drive?: string; readonly shelf?: string; readonly slot?: string; readonly reason?: string };
/** Where an OSD is. `reason` is set whenever `known` is false. `devices` is absent in the overview. */
export type OSDPlace = { readonly id: number; readonly host?: string; readonly crush_host?: string; readonly known: boolean; readonly reason?: string; readonly devices?: readonly OSDDevice[]; readonly shelves: readonly string[]; /** In the OSD view: what pulling its data drive does. */ readonly pull?: Pull };
export type ShelfBucket = { readonly name: string; readonly type: string; readonly osds: readonly number[]; readonly shelf?: string; readonly reason?: string };
/** A place worth a look: a data drive of an OSD that is down or out, or a slot whose drive no host presents. `shelf` and `slot` only when the slot rule proves them, else `reason`. */
export type ShelfLook = {
  readonly id: string;
  /** `last_copy`: an OSD that is up and in, not placed, whose own pull is `last_copy` or `maybe_last`; `db_down`: a DB or WAL drive whose OSDs are all down (with one OSD, either of its drives may have failed: `reason` says so). */
  readonly why: 'last_copy' | 'db_down' | 'down' | 'out' | 'not_presented';
  /** The `id` of the `db_down` entry this OSD is down because of. */
  readonly cause?: string;
  readonly pull?: Pull;
  /** Every OSD on the drive, with its role; none for a slot not presented. */
  readonly osds: readonly SlotOSD[];
  readonly host?: string;
  readonly shelf?: string;
  readonly shelf_name?: string;
  readonly slot?: string;
  readonly slot_number?: number;
  readonly slot_label?: string;
  readonly model?: string;
  /** Only when the answer is `sensitive`. */
  readonly serial?: string;
  readonly reason?: string;
};
/** One view of the shelves: `overview` (`{}`: shelves without slots, only the OSDs not placed, at most 200, without devices), `shelf` (`{ shelf }`) or `osd` (`{ osd }`). */
export type Shelves = Dated & {
  readonly broker: BrokerState;
  readonly reason?: string;
  readonly fix?: string;
  readonly view: 'overview' | 'shelf' | 'osd';
  /** Serial numbers, WWNs and enclosure ids are in the answer; false: held back (no `sensitive: true` in the cluster file). */
  readonly sensitive: boolean;
  readonly hosts: readonly ShelfHost[];
  readonly shelves: readonly Shelf[];
  readonly drives: readonly ShelfDrive[];
  readonly osds: readonly OSDPlace[];
  /** OSDs not placed that may be in every shelf and behind every host that was read: they belong to every shelf's `unplaced` and every host's `behind_unplaced`, which leave them out. */
  readonly anywhere: readonly number[];
  /** OSDs the view leaves out of `osds`. */
  readonly more_osds?: number;
  /** Entries whose pull is `last_copy` or `maybe_last` without `assumed` first (`why: 'last_copy'` entries lead), then `db_down`, `down`, `not_presented`, `out`; at most 200 in the overview. */
  readonly look: readonly ShelfLook[];
  readonly more_look?: number;
  readonly crush: readonly ShelfBucket[];
  readonly actions: readonly NextAction[];
  readonly placed: number;
  readonly unplaced: number;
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
  return `${unit === 0 ? Math.round(value) : value.toFixed(value < 10 ? 2 : 1)} ${UNITS[unit]}`;
}

const grouped = new Intl.NumberFormat('en-US');
export const formatCount = (value: number): string => grouped.format(value);

/** The plural of a word of the CRUSH hierarchy: "hosts", "shelves", "chassis". */
export const pluralOf = (one: string): string => (one.endsWith('shelf') ? `${one.slice(0, -1)}ves` : /(?:s|x|ch)$/.test(one) ? (one === 'chassis' ? one : `${one}es`) : one.endsWith('copy') ? `${one.slice(0, -1)}ies` : `${one}s`);

/** "1 placement group", "32 placement groups". */
export const counted = (value: number, one: string, other = pluralOf(one)): string => `${formatCount(value)} ${value === 1 ? one : other}`;

/** A percent with one decimal under 10, and never "0%" for a value above zero or "100%" for one below. */
export function formatPercent(percent: number): string {
  if (percent > 0 && percent < 0.1) return '<0.1%';
  if (percent < 100 && percent > 99.9) return '99.9%';
  return `${percent < 10 && !Number.isInteger(percent) ? percent.toFixed(1) : percent > 99 && percent < 100 ? percent.toFixed(1) : Math.round(percent)}%`;
}

/** What a rate says, or that the cluster did not report one: no value is not zero. */
export const rateWords = (value: number | undefined, unit: 'bytes' | 'ops'): string =>
  value === undefined ? 'Not reported' : unit === 'bytes' ? `${formatBytes(value)}/s` : `${formatCount(value)} ops/s`;

/** Red is for what went wrong. A part that was not asked for yet, or that the cluster does not have, is neutral. */
export const PART_ROLE: Readonly<Record<PartState, StatusRole>> = { ok: 'healthy', pending: 'stopped', stale: 'attention', failed: 'error', denied: 'error', unsupported: 'stopped' };

export const PART_LABEL: Readonly<Record<PartState, string>> = { ok: 'Read', pending: 'Not read yet', stale: 'Old', failed: 'Failed', denied: 'Denied', unsupported: 'Not offered' };

type PartNote = Pick<Unread, 'state' | 'cause' | 'late'>;

/**
 * A part whose data is about to be read again: the cluster has a newer version, or the connection or the manager has just come back. It happens with every change of the OSD map, so the pages say it quietly and never as something wrong. A part that waits too long is old like any other.
 */
export const isUpdating = (note: PartNote): boolean => note.state === 'stale' && note.late !== true && (note.cause === 'changed' || note.cause === 'interrupted');

export const partRole = (note: PartNote): StatusRole => (isUpdating(note) ? 'info' : PART_ROLE[note.state]);
export const partLabel = (note: PartNote): string => (isUpdating(note) ? 'Updating' : PART_LABEL[note.state]);

/** What stands in the place of a value whose part has no data. "Failed" there would be read as the state of what the value counts. */
export const NO_VALUE: Readonly<Record<Exclude<PartState, 'ok' | 'stale'>, string>> = { pending: 'Not read yet', failed: 'Not read', denied: 'Denied', unsupported: 'Not offered' };

/** What a person calls a part of the cluster. A part this table does not know is called by its id. */
const PART_NAMES: Readonly<Record<string, string>> = {
  status: 'Status and health',
  health: 'Health details',
  osd_map: 'OSD map and CRUSH map',
  osdmap: 'OSD map and CRUSH map',
  usage: 'OSD usage',
  pool_usage: 'Pool usage',
  pool_io: 'Pool I/O',
  autoscale: 'PG autoscaler',
  pgs: 'Placement groups',
  pg_details: 'Details of placement groups that are not clean',
  metadata: 'OSD metadata',
  mons: 'Monitors',
  mgrs: 'Managers',
  fs: 'File systems',
  balancer: 'Balancer',
  progress: 'Recovery progress',
  config: 'Stored configuration',
  versions: 'Daemon versions',
  devices: 'Devices',
  crashes: 'Crash reports',
  log: 'Health lines of the cluster log',
};
export const partName = (part: string): string => PART_NAMES[part] ?? part;

/** The parts that are not fresh, in the order the backend lists them. */
export const unreadParts = (cluster: ClusterBody): readonly PartBody[] => cluster.parts.filter((part) => part.state !== 'ok');

/** A time as a person reads it, or undefined for one that is not there. */
export const timeWords = (iso: string | undefined): string | undefined => {
  const at = iso === undefined ? Number.NaN : Date.parse(iso);
  return Number.isNaN(at) ? undefined : new Date(at).toLocaleString();
};

/** Why the backend could not read a part (`cause`). A code this table does not know says nothing. */
const CAUSE_WORDS: Readonly<Record<string, string>> = {
  connection_lost: 'the connection is lost',
  wrong_cluster: 'another cluster answers',
  no_quorum: 'the monitors do not answer',
  no_answer: 'the status of the cluster did not come in time',
  status_late: 'no new status came in time, so nothing shows that it is current',
  no_active_manager: 'no manager is active',
  not_found: 'the command was not found',
  timeout: 'the command took too long',
  too_large: 'the answer is too large',
  malformed: 'the answer could not be understood',
  inconsistent: 'the cluster changed while it was read',
};

/** Why data that should have been renewed is still old. */
export const LATE_WORDS: Readonly<Record<string, string>> = {
  changed: 'The cluster has a newer version, and it was not read yet',
  interrupted: 'The connection or the manager was interrupted, and the data was not read again since',
};

/** Why a part is not fresh, in words: what was refused, what is missing, or when the data is from. */
export function partWords(part: PartBody): string {
  const commands = part.commands.length === 0 ? '' : ` (${part.commands.join(', ')})`;
  const why = CAUSE_WORDS[part.cause ?? ''];
  const cause = why === undefined ? '' : `: ${why}`;
  switch (part.state) {
    case 'denied':
      return `The cluster refused the commands${commands}.${part.data_at === undefined ? '' : ` The data is from ${timeWords(part.data_at)}.`}`;
    case 'unsupported':
      return `This cluster does not offer the commands${commands}.`;
    case 'stale': {
      const at = timeWords(part.data_at);
      if (isUpdating(part)) return `${part.cause === 'changed' ? 'The cluster has a newer version' : 'It was read before the connection or the manager was interrupted'}, and it is read again in a moment.${at === undefined ? '' : ` The data is from ${at}.`}`;
      if (part.late === true) return `${LATE_WORDS[part.cause ?? ''] ?? 'It was not read again'}.${at === undefined ? '' : ` The data is from ${at}.`}`;
      return `It could not be read again${cause}.${at === undefined ? '' : ` The data is from ${at}.`}`;
    }
    case 'ok':
      return 'It is current.';
    case 'pending':
      return cause === '' ? `It is read in the first seconds of a connection${commands}.` : `It was not read yet${cause}${commands}.`;
    default:
      return `It could not be read${cause}${commands}.`;
  }
}

/** Why a value of a record is absent: the state of the part that would hold it, or that the cluster did not report it. */
export function absentWords(body: Observed, part: string): string {
  const note = body.unread?.find((candidate) => candidate.part === part);
  switch (note?.state) {
    case 'denied':
      return `Denied: the credentials may not read ${partName(part).toLowerCase()}`;
    case 'unsupported':
      return `Not offered: this cluster has no ${partName(part).toLowerCase()} data`;
    case 'pending':
      return `Not read yet: ${partName(part).toLowerCase()}`;
    case 'failed':
      return `Not read: ${partName(part).toLowerCase()} could not be read`;
    default:
      return 'The cluster did not report it';
  }
}

/** The one word that stands for a value that is absent, so that denied, not offered and not read are told apart at a glance. Undefined: the part was read and the cluster did not report the value. */
export function absentWord(body: Observed | undefined, part: string): string | undefined {
  const state = body?.unread?.find((candidate) => candidate.part === part)?.state;
  return state === undefined || state === 'ok' || state === 'stale' ? undefined : NO_VALUE[state];
}

/** The value of a part that is no longer renewed, also because its commands are refused by now. */
export const isStale = (body: Observed | undefined, part: string): boolean =>
  body?.unread?.some((note) => note.part === part && (note.state === 'stale' || note.data_at !== undefined) && note.state !== 'ok' && !isUpdating(note)) === true;

/** A state from old data: it is not told as good, and says that it is old. */
export const agedState = <T extends { readonly label: string; readonly role: StatusRole }>(state: T, old: boolean): T =>
  !old || state.label.endsWith(' (old)') ? state : { ...state, label: `${state.label.replace(/ \((?:unconfirmed|unreliable)\)$/, '')} (old)`, role: state.role === 'healthy' ? 'info' : state.role };

/** The one short line over a list whose records hold parts that are not fresh, at most 40 characters. */
export function freshnessCue(body: Observed | undefined): string | undefined {
  const unread = (body?.unread ?? []).filter((note) => !isUpdating(note));
  const first = unread[0];
  if (first === undefined) return undefined;
  const text = `${partName(first.part)}: ${partLabel(first).toLowerCase()}${unread.length > 1 ? `, ${unread.length - 1} more` : ''}`;
  return text.length > 40 ? `${text.slice(0, 39)}…` : text;
}
