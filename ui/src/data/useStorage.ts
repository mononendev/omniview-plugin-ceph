import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';

import type { CephConnection } from './connection';
import { useAnswer, type Answer } from './useAnswer';

// The answers of the storage explorer, as the read actions of the backend give them (`pkg/plugin/storage_rbd.go`, `storage_rgw.go`, records of `pkg/storage`). Their shapes are tested against answers that those actions made
// (`pages/storage/answers.golden.json`). A page draws what is here and tells what is missing; nothing is read until a page asks.

/** The read actions of the explorer. */
export const STORAGE_ACTIONS = { images: 'storage_images', image: 'storage_image', buckets: 'storage_buckets', bucket: 'storage_bucket', users: 'storage_s3_users' } as const;

/** How a part of the explorer stands (`storage.State`). */
export type StorageState = 'off' | 'not-read' | 'reading' | 'ok' | 'partial' | 'denied' | 'missing' | 'unsupported' | 'failed' | 'none';

export type StoragePart = { readonly state: StorageState; readonly reason: string; readonly read_at: string };

/** A number that is read only when that is cheap. */
export type Measure = { readonly state: 'measured' | 'not-measured'; readonly bytes: number; readonly why: string };

export type ImageLink = { readonly id: string; readonly pool: string; readonly namespace: string; readonly name: string; readonly snapshot: string; readonly trash: boolean };

export type Snapshot = { readonly id: number; readonly name: string; readonly size: number; readonly kind: string; readonly protected: boolean; readonly created: string; readonly used: Measure };

/** The address is empty unless the connection has `sensitive: true`. */
export type Watcher = { readonly client: string; readonly address: string };

export type Mirroring = { readonly mode: string; readonly state: string; readonly primary: boolean };

export type Image = {
  readonly id: string;
  readonly pool: string;
  readonly namespace: string;
  readonly name: string;
  readonly image_id: string;
  /** False: the name is listed, but the plugin does not put it in a command. */
  readonly readable: boolean;
  readonly header_read: boolean;
  readonly size: number;
  readonly used: Measure;
  readonly object_size: number;
  readonly format: number;
  readonly features: readonly string[];
  readonly flags: readonly string[];
  readonly data_pool: string;
  readonly created: string;
  readonly modified: string;
  readonly snapshots: number;
  readonly newest_snapshot: string;
  readonly parent?: ImageLink;
  readonly children: readonly ImageLink[];
  readonly children_read: boolean;
  readonly snapshot_list: readonly Snapshot[];
  readonly watchers: readonly Watcher[];
  readonly watchers_read: boolean;
  readonly mirroring?: Mirroring;
  readonly looks_like: string;
  readonly guest: number;
};

export type TrashEntry = { readonly id: string; readonly pool: string; readonly namespace: string; readonly name: string; readonly source: string; readonly deleted_at: string; readonly expires_at: string };

export type PoolImages = {
  readonly pool: string;
  readonly namespaces: number;
  readonly images: number;
  readonly provisioned: number;
  readonly headers_read: number;
  /** Counted only when `trash_read`: the trash of every namespace was read. */
  readonly trash: number;
  readonly trash_read: boolean;
  /** Only when `mirroring_read`. */
  readonly mirroring: string;
  readonly mirroring_read: boolean;
  readonly trash_list: readonly TrashEntry[];
  readonly part: StoragePart;
};

/** What a page of a list says beside its rows: how many match, where the next page starts ("" at the end), and how many rows of this page wait for their details. */
/** Every answer of the explorer carries the time of its run in ms: it makes each delivery differ, which the runtime counts (an equal answer is not shown). Pages never show it. */
export type Stamped = { readonly answered_at: number };
export type Paged = Stamped & { readonly total: number; readonly next_cursor: string; readonly pending: number };

/** The answer of `storage_images`. */
export type ImagePage = Paged & { readonly fsid: string; readonly part: StoragePart; readonly pools: readonly PoolImages[]; readonly images: readonly Image[] };

/** The answer of `storage_image`: the image, and how each part of it was read. */
export type OpenedImage = Stamped & {
  readonly fsid: string;
  readonly image: Image;
  readonly snapshots: StoragePart;
  readonly children: StoragePart;
  readonly watchers: StoragePart;
  readonly used: StoragePart;
  /** What the name suggests, said as a guess; "" when it suggests nothing. */
  readonly looks_like_note: string;
  /** The addresses of the watchers are in the answer. */
  readonly sensitive: boolean;
};

export type Gateway = {
  readonly part: StoragePart;
  readonly present: boolean;
  readonly daemons: number;
  readonly realms: readonly string[];
  readonly zonegroups: readonly string[];
  readonly zones: readonly string[];
  readonly zone: string;
};

export type Quota = { readonly enabled: boolean; readonly max_bytes: number; readonly max_objects: number; readonly fill: number };

/** How a bucket is public: an ACL or a policy lets the world in; `authenticated` lets every user of the gateway in; `unknown` is not "no". */
export type Public = 'acl' | 'policy' | 'authenticated' | 'no' | 'unknown';

export type Bucket = {
  readonly id: string;
  readonly name: string;
  readonly tenant: string;
  readonly owner: string;
  readonly readable: boolean;
  readonly stats_read: boolean;
  /** The stats count the size and the objects: false for a bucket without an index here, whose stats say 0 and 0. */
  readonly size_known: boolean;
  readonly bytes: number;
  readonly objects: number;
  readonly quota: Quota;
  readonly created: string;
  readonly placement: string;
  readonly zonegroup: string;
  readonly shards: number;
  /** "OK", "WARN n%", "OVER n%", "indexless" (a bucket without an index), "no local index" (its index is in another zone group), "" when not read. */
  readonly fill_status: string;
  readonly reshard: '' | 'queued' | 'in-progress' | 'needed';
  readonly versioning: string;
  readonly object_lock: boolean;
  readonly public: Public;
};

/** The answer of `storage_buckets`. `owners_unknown` counts the buckets whose owner is not known yet: a search by owner has not seen them. */
export type BucketPage = Paged & { readonly part: StoragePart; readonly gateway: Gateway; readonly buckets: readonly Bucket[]; readonly owners_unknown: number };

/** The answer of `storage_bucket`: no bucket when the part is not whole (off, no gateway, denied ...). */
export type OpenedBucket = Stamped & { readonly part: StoragePart; readonly bucket?: Bucket; readonly public_why: string };

export type S3User = {
  readonly id: string;
  readonly tenant: string;
  /** -1 when not known; `bucket_ids` are the buckets, from `bucket limit check`, which leaves out a bucket without an index. */
  readonly buckets: number;
  readonly bucket_ids: readonly string[];
  readonly stats_read: boolean;
  readonly bytes: number;
  readonly objects: number;
  readonly last_sync: string;
};

/** The answer of `storage_s3_users`: every user, without pages. */
export type UserList = Stamped & { readonly part: StoragePart; readonly users: readonly S3User[]; readonly total: number; readonly pending: number };

/** What names an image to the action that reads it. */
export type ImageRef = { readonly pool: string; readonly namespace?: string; readonly image: string };
export type BucketRef = { readonly tenant?: string; readonly bucket: string };

/** How soon an answer is asked for again while details are still being read. */
const AGAIN = 5500;
/**
 * Answers that bring nothing new this many times in a row are not asked for again: the reader has given up on the rest, and the answer says why. That takes longer than a minute, because the lists may have used the
 * commands of this minute, and then nothing moves until the next one. Only answers count: an ask whose answer has not come yet is not a
 * stall (the storage commands run one at a time, at most 30 a minute, and a bucket takes three).
 */
const STALLED = Math.ceil(75_000 / AGAIN);
/** Never more asks than this for one question while its page is open, whatever the answers do: ten minutes (110 asks 5.5 s apart). */
const MOST_ASKS = 110;
/**
 * An ask that is still out after this long counts as answered with nothing new. The runtime shows no equal answer (data and generation stay: useBinding), so a stalled reader looks the same as a running one; a round of
 * storage commands takes up to a minute at the pace of the connection and 20 s of reads, so 90 s is a read that really ran, and no ask is made over it before.
 */
const OUT_TICKS = Math.ceil(90_000 / AGAIN);

/**
 * Asks the same question again while the reader is still filling what it was asked about, and stops when it fills nothing more. `left` is how many records still wait; undefined is nothing to wait for. `generation`
 * counts the answers the host delivered (an equal answer is none); `ask` reads again and rejects when the host could not take it.
 */
function useFilling(question: string, ask: () => Promise<void>, left: number | undefined, generation: number): { readonly stopped: boolean; readonly again: () => void } {
  // Where it gave up, for this question and this count: a new count is progress, and a new question starts over.
  const [gaveUp, setGaveUp] = useState<{ readonly question: string; readonly left: number }>();
  const stopped = left !== undefined && left > 0 && gaveUp !== undefined && gaveUp.question === question && gaveUp.left === left;
  const waiting = left !== undefined && left > 0 && !stopped;
  // The asks of the question live beside the timer, so that a new identity of `ask` does not start the count again.
  // seen: the generation at the last ask; out: an ask whose answer has not come yet; since: the tick of that ask.
  const still = useRef<{ question: string; left: number | undefined; asks: number; all: number; seen: number; out: boolean; since: number }>({ question, left: undefined, asks: 0, all: 0, seen: 0, out: false, since: 0 });
  const asking = useRef(ask);
  const latest = useRef(generation);
  useEffect(() => {
    asking.current = ask;
    latest.current = generation;
  }, [ask, generation]);
  useEffect(() => {
    if (!waiting) return undefined;
    if (still.current.question !== question) still.current = { question, left, asks: 0, all: 0, seen: latest.current, out: false, since: 0 };
    else if (still.current.left !== left) still.current = { ...still.current, left, asks: 0, seen: latest.current, out: false };
    const timer = setInterval(() => {
      const now = still.current;
      now.all += 1;
      // No new delivery since the last ask: that read may still be running (a round of storage commands can take a minute), and an ask now would stand in its place. After 90 s it is taken as answered with
      // nothing new, which is a stall; a new delivery with the same count is one too.
      if (now.out && latest.current === now.seen) {
        if (now.all - now.since < OUT_TICKS) {
          if (now.all >= MOST_ASKS) {
            clearInterval(timer);
            setGaveUp({ question, left: left ?? 0 });
          }
          return;
        }
      }
      if (now.out) now.asks += 1;
      now.seen = latest.current;
      if (now.asks >= STALLED || now.all >= MOST_ASKS) {
        clearInterval(timer);
        setGaveUp({ question, left: left ?? 0 });
        return;
      }
      now.out = true;
      now.since = now.all;
      const mine = now;
      asking.current().catch(() => {
        // The host could not take the ask: nothing runs for it, and it is a stall like any other.
        if (still.current === mine && mine.out) {
          mine.out = false;
          mine.asks += 1;
        }
      });
    }, AGAIN);
    return () => clearInterval(timer);
  }, [waiting, left, question]);
  // "Read again" starts the asks of the question over.
  const again = useCallback(() => {
    still.current = { question, left: undefined, asks: 0, all: 0, seen: latest.current, out: false, since: 0 };
    setGaveUp(undefined);
  }, [question]);
  return { stopped, again };
}

/** An answer whose parts that wait are asked again by themselves; `stopped` when the page gave up asking, and `retry` starts the asks over. */
export type FillingAnswer<T> = Answer<T> & { readonly stopped: boolean };

function useFilled<T>(connection: CephConnection, action: string, params: Readonly<Record<string, unknown>> | undefined, left: (data: T) => number): FillingAnswer<T> {
  const question = useMemo(() => JSON.stringify([connection.connection ?? '', action, params ?? null]), [connection.connection, action, params]);
  // An explicit "Read again" asks with `again` counted up: the plugin then reads anew what is older than a few seconds, where the automatic asks take what it keeps for a minute. Only that ask carries it: once its
  // answer is in, the question is the plain one again, and the plugin serves it from what that read kept.
  const [again, setAgain] = useState<{ readonly question: string; readonly n: number; readonly done: boolean }>();
  const asking = again !== undefined && again.question === question && !again.done;
  const asked = useMemo(() => (params === undefined || again === undefined || !asking ? params : { ...params, again: again.n }), [params, again, asking]);
  const answer = useAnswer<T>(connection, action, asked);
  if (asking && again !== undefined && answer.state === 'ready' && answer.data !== undefined) setAgain({ ...again, done: true });
  // The answer of the same question stays on the page while the binding changes under it (`again` is added for the explicit ask and dropped after it): the runtime opens another view for another binding, which has no data until the
  // host answers it.
  const [kept, setKept] = useState<{ readonly question: string; readonly data: T }>();
  if (answer.data !== undefined && (kept?.data !== answer.data || kept.question !== question)) setKept({ question, data: answer.data });
  const shown = answer.data ?? (kept?.question === question && connection.status === 'ready' ? kept.data : undefined);
  const holding = answer.data === undefined && shown !== undefined && answer.state === 'loading';
  const { stopped, again: restart } = useFilling(question, answer.ask ?? (() => Promise.resolve()), answer.state === 'failed' || shown === undefined ? undefined : left(shown), answer.generation ?? 0);
  const retry = useCallback(() => {
    restart();
    setAgain((before) => ({ question, n: (before?.question === question ? before.n : 0) + 1, done: false }));
  }, [restart, question]);
  return useMemo(() => (holding ? { ...answer, data: shown, state: 'ready' as const, retry, stopped } : { ...answer, retry, stopped }), [answer, holding, shown, retry, stopped]);
}

// What this window learnt of the storage of a connection, beyond one page: the totals of the pools whose images were read, and the images and buckets that a page found gone. A page that is opened later uses it
// without reading anything.
/** The totals of a pool over all its namespaces, and when the answer that holds them was read. */
export type KnownPool = { readonly totals: PoolImages; readonly readAt: string };
type Memory = { readonly pools: Map<string, KnownPool>; readonly gone: Map<string, number> };
const memory: Memory = { pools: new Map(), gone: new Map() };
let memoryVersion = 0;
const listeners = new Set<() => void>();
const changed = (): void => {
  memoryVersion += 1;
  for (const listener of listeners) listener();
};
const subscribe = (listener: () => void): (() => void) => {
  listeners.add(listener);
  return () => listeners.delete(listener);
};
const useMemoryVersion = (): number => useSyncExternalStore(subscribe, () => memoryVersion);
const keyOf = (...parts: readonly string[]): string => parts.join('\u0000');
/** A mark of a gone object is dropped after this long: every list has been read again by then. */
const GONE_FOR = 10 * 60_000;

/** Notes that an image or a bucket was found gone by its own page, so that the lists of this window stop showing it until a list that was read later names it again. */
export function markGone(connection: string | undefined, kind: 'image' | 'bucket', id: string, now = Date.now()): void {
  if (connection === undefined) return;
  for (const [key, at] of memory.gone) if (now - at > GONE_FOR) memory.gone.delete(key);
  memory.gone.set(keyOf(connection, kind, id), now);
  changed();
}

/** The rows of a list without those found gone after the list was read (`readAt`, whole seconds). */
export function withoutGone<T extends { readonly id: string }>(connection: string | undefined, kind: 'image' | 'bucket', rows: readonly T[], readAt: string): readonly T[] {
  if (connection === undefined || memory.gone.size === 0) return rows;
  const read = Date.parse(readAt);
  const kept = rows.filter((row) => {
    const at = memory.gone.get(keyOf(connection, kind, row.id));
    // A list read in a later second than the mark is newer: what it names exists again.
    return at === undefined || (!Number.isNaN(read) && read >= Math.floor(at / 1000) * 1000 + 1000);
  });
  return kept.length === rows.length ? rows : kept;
}

/**
 * Keeps the totals of the pools of an answer that covers every namespace (asked without a namespace): an answer of one namespace counts only that one. A trash or mirroring that this answer did not read leaves what an
 * earlier answer read, with that answer's values.
 */
export function rememberPools(connection: string, pools: readonly PoolImages[], readAt: string): void {
  for (const pool of pools) {
    const key = keyOf(connection, pool.pool);
    const before = memory.pools.get(key)?.totals;
    let totals = pool;
    if (before !== undefined && !pool.trash_read && before.trash_read) totals = { ...totals, trash: before.trash, trash_read: true, trash_list: before.trash_list };
    if (before !== undefined && !pool.mirroring_read && before.mirroring_read) totals = { ...totals, mirroring: before.mirroring, mirroring_read: true };
    memory.pools.set(key, { totals, readAt });
  }
  if (pools.length > 0) changed();
}

/** The totals of the images of a pool over all its namespaces, when a page of this window read them; undefined when none did. Reads nothing. */
export function useKnownPoolImages(connection: CephConnection, pool: string | undefined): KnownPool | undefined {
  useMemoryVersion();
  return connection.connection === undefined || pool === undefined ? undefined : memory.pools.get(keyOf(connection.connection, pool));
}

/** Marks the object of a page gone when its read says that it does not exist. */
function useGoneOnNotFound(connection: CephConnection, kind: 'image' | 'bucket', id: string | undefined, code: string | undefined): void {
  const at = connection.connection;
  useEffect(() => {
    if (code === 'NOT_FOUND' && id !== undefined) markGone(at, kind, id);
  }, [at, kind, id, code]);
}

/** One page of a list action. Its rows are asked again while some wait for their details. */
export function useStoragePage<T extends Paged>(connection: CephConnection, action: typeof STORAGE_ACTIONS.images | typeof STORAGE_ACTIONS.buckets, params: Readonly<Record<string, unknown>> | undefined): FillingAnswer<T> {
  const answer = useFilled<T>(connection, action, params, pendingOf);
  // Only an answer of every namespace counts a pool's images; one of a single namespace would set the pool's totals to that namespace.
  const everyNamespace = params !== undefined && params['namespace'] === undefined;
  const page = action === STORAGE_ACTIONS.images && everyNamespace ? (answer.data as ImagePage | undefined) : undefined;
  const at = connection.connection;
  useEffect(() => {
    if (at === undefined || page === undefined) return;
    rememberPools(at, page.pools, page.part.read_at);
  }, [at, page]);
  // A gone mark hides rows of this page: its rows are drawn again when one is set.
  useMemoryVersion();
  return answer;
}

export function useImagePage(connection: CephConnection, params: Readonly<Record<string, unknown>> | undefined): FillingAnswer<ImagePage> {
  return useStoragePage<ImagePage>(connection, STORAGE_ACTIONS.images, params);
}

export function useBucketPage(connection: CephConnection, params: Readonly<Record<string, unknown>> | undefined): FillingAnswer<BucketPage> {
  return useStoragePage<BucketPage>(connection, STORAGE_ACTIONS.buckets, params);
}

/** The id of an image record, as the backend names it. */
export const imageIdOf = (ref: ImageRef): string => [ref.pool, ref.namespace ?? '', ref.image].filter((part) => part !== '').join('/');

/** The id of a bucket record, as the backend names it. */
export const bucketIdOf = (ref: BucketRef): string => ((ref.tenant ?? '') === '' ? ref.bucket : `${ref.tenant}/${ref.bucket}`);

const pendingOf = (data: { readonly pending: number }): number => data.pending;

/** The parts of an opened image that the pace of the connection left for the next ask. */
const waitingParts = (opened: OpenedImage): number =>
  [opened.snapshots, opened.children, opened.watchers, opened.used].filter((part) => part.state === 'partial' || part.state === 'reading' || part.state === 'not-read').length + (opened.image.header_read ? 0 : 1);

export function useImage(connection: CephConnection, ref: ImageRef | undefined): FillingAnswer<OpenedImage> {
  const pool = ref?.pool;
  const namespace = ref?.namespace ?? '';
  const name = ref?.image;
  const params = useMemo(() => (pool === undefined || name === undefined ? undefined : { pool, namespace, image: name }), [pool, namespace, name]);
  const answer = useFilled<OpenedImage>(connection, STORAGE_ACTIONS.image, params, waitingParts);
  useGoneOnNotFound(connection, 'image', ref === undefined ? undefined : imageIdOf(ref), answer.state === 'failed' ? answer.code : undefined);
  return answer;
}

export function useBucket(connection: CephConnection, ref: BucketRef | undefined): Answer<OpenedBucket> {
  const answer = useAnswer<OpenedBucket>(connection, STORAGE_ACTIONS.bucket, ref === undefined ? undefined : { tenant: ref.tenant ?? '', bucket: ref.bucket });
  useGoneOnNotFound(connection, 'bucket', ref === undefined ? undefined : bucketIdOf(ref), answer.state === 'failed' ? answer.code : undefined);
  return answer;
}

const NO_PARAMS = {};

export function useS3Users(connection: CephConnection, asked = true): FillingAnswer<UserList> {
  const answer = useFilled<UserList>(connection, STORAGE_ACTIONS.users, asked ? NO_PARAMS : undefined, pendingOf);
  return answer;
}

/** The pages of a list that were asked one after another: the first page, then each page that "Show more" asked for. A page after the first is read by a `MorePage` that hands its answer up with `onPage`. */
export function usePages<T extends Paged>(key: string, first: T | undefined): {
  readonly lists: readonly T[];
  readonly cursors: readonly string[];
  readonly onPage: (cursor: string, list: T) => void;
  readonly more: (() => void) | undefined;
  readonly loadingMore: boolean;
} {
  type Held = { readonly key: string; readonly cursors: readonly string[]; readonly pages: ReadonlyMap<string, T> };
  const [held, setHeld] = useState<Held>({ key, cursors: [], pages: new Map() });
  // What was read for another question is not part of this list.
  const now: Held = held.key === key ? held : { key, cursors: [], pages: new Map() };
  const onPage = useCallback(
    (cursor: string, list: T) =>
      setHeld((before) => {
        const base: Held = before.key === key ? before : { key, cursors: [], pages: new Map() };
        return { ...base, pages: new Map(base.pages).set(cursor, list) };
      }),
    [key],
  );
  const lists = useMemo(() => (first === undefined ? [] : [first, ...now.cursors.flatMap((cursor) => now.pages.get(cursor) ?? [])]), [first, now.cursors, now.pages]);
  const last = lists[lists.length - 1];
  const arrived = lists.length === now.cursors.length + 1;
  const next = arrived && last !== undefined && last.next_cursor !== '' ? last.next_cursor : undefined;
  return { lists, cursors: now.cursors, onPage, more: next === undefined ? undefined : () => setHeld({ ...now, cursors: [...now.cursors, next] }), loadingMore: now.cursors.length > 0 && !arrived };
}

/** The rows of the pages of a list, each once, without those found gone. */
export function rowsOf<T extends { readonly id: string }, L extends { readonly part: StoragePart }>(connection: string | undefined, kind: 'image' | 'bucket', lists: readonly L[], rows: (list: L) => readonly T[]): readonly T[] {
  const seen = new Set<string>();
  return lists.flatMap((list) => withoutGone(connection, kind, rows(list), list.part.read_at)).filter((row) => (seen.has(row.id) ? false : (seen.add(row.id), true)));
}
