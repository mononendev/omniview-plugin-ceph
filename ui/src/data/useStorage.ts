import { useEffect, useState } from 'react';

import type { AnswerData } from '../ceph';
import type { CephConnection } from './connection';
import { useAnswer, type Answer } from './useAnswer';

// The records of the storage explorer, as the read actions of the backend answer them (`pkg/storage`). A page draws what is here and tells what is missing; nothing is read until a page asks.

/** The read actions of the explorer (`pkg/plugin/storage_rbd.go`, `storage_rgw.go`). */
export const STORAGE_ACTIONS = { images: 'storage-images', image: 'storage-image', buckets: 'storage-buckets', bucket: 'storage-bucket', users: 'storage-s3-users' } as const;

/** How a part of the explorer stands (`storage.State`). */
export type StorageState = 'off' | 'not-read' | 'reading' | 'ok' | 'partial' | 'denied' | 'missing' | 'unsupported' | 'failed' | 'none';

export type StoragePart = { readonly state: StorageState; readonly reason: string; readonly read_at: string };

/** A number that is read only when that is cheap. */
export type Measure = { readonly state: 'measured' | 'not-measured'; readonly bytes: number; readonly why: string };

type Dated = { readonly data?: AnswerData };

export type ImageLink = { readonly id: string; readonly pool: string; readonly namespace: string; readonly name: string; readonly snapshot: string; readonly trash: boolean };

export type Snapshot = { readonly id: number; readonly name: string; readonly size: number; readonly kind: string; readonly protected: boolean; readonly created: string; readonly used: Measure };

/** The address is empty unless the connection has `sensitive: true`. */
export type Watcher = { readonly client: string; readonly address: string };

export type Mirroring = { readonly mode: string; readonly state: string; readonly primary: boolean };

export type Image = Dated & {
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
  readonly trash: number;
  readonly mirroring: string;
  readonly trash_list: readonly TrashEntry[];
  readonly part: StoragePart;
};

export type ImageList = Dated & {
  readonly part: StoragePart;
  readonly pools: readonly PoolImages[];
  readonly images: readonly Image[];
  readonly total: number;
  readonly next_cursor: string;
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

export type Bucket = Dated & {
  readonly id: string;
  readonly name: string;
  readonly tenant: string;
  readonly owner: string;
  readonly readable: boolean;
  readonly stats_read: boolean;
  readonly bytes: number;
  readonly objects: number;
  readonly quota: Quota;
  readonly created: string;
  readonly placement: string;
  readonly zonegroup: string;
  readonly shards: number;
  readonly fill_status: string;
  readonly reshard: string;
  readonly versioning: string;
  readonly object_lock: boolean;
  readonly public: string;
};

export type BucketList = Dated & { readonly part: StoragePart; readonly gateway: Gateway; readonly buckets: readonly Bucket[] };

export type S3User = {
  readonly id: string;
  readonly tenant: string;
  readonly buckets: number;
  readonly stats_read: boolean;
  readonly bytes: number;
  readonly objects: number;
  readonly last_sync: string;
};

export type UserList = Dated & { readonly part: StoragePart; readonly users: readonly S3User[] };

/** What names an image to the action that reads it. */
export type ImageRef = { readonly pool: string; readonly namespace?: string; readonly image: string };
export type BucketRef = { readonly tenant?: string; readonly bucket: string };

/** How soon an answer is asked for again while headers or stats are still being read. */
const AGAIN = 4000;
/** An answer that brings nothing new this many times in a row is not asked for again: the reader has given up on the rest, and the answer says why. */
const STALLED = 3;

/**
 * Asks the same question again while the reader is still filling what it was asked about, and stops when it fills nothing more. `left` is how many records still wait; undefined is nothing to wait for.
 */
function useFilling(retry: () => void, left: number | undefined): void {
  // The count at which it gave up: a new count is progress, and asks again.
  const [gaveUp, setGaveUp] = useState<number>();
  const waiting = left !== undefined && left > 0 && gaveUp !== left;
  useEffect(() => {
    if (!waiting) return undefined;
    let still = 0;
    const timer = setInterval(() => {
      still += 1;
      if (still >= STALLED) {
        clearInterval(timer);
        setGaveUp(left);
        return;
      }
      retry();
    }, AGAIN);
    return () => clearInterval(timer);
  }, [waiting, left, retry]);
}

/** How many images of a list still have no header. */
export const unreadImages = (list: ImageList | undefined): number | undefined => (list === undefined ? undefined : list.images.filter((image) => image.readable && !image.header_read).length);

/** The images of one page of the list. The headers are read in rounds for the page that is shown, so the question is asked again until they are. */
export function useImagePage(connection: CephConnection, params: Readonly<Record<string, unknown>> | undefined): Answer<ImageList> {
  const answer = useAnswer<ImageList>(connection, STORAGE_ACTIONS.images, params);
  useFilling(answer.retry, answer.state === 'failed' ? undefined : unreadImages(answer.data));
  return answer;
}

export function useImage(connection: CephConnection, ref: ImageRef | undefined): Answer<Image> {
  const answer = useAnswer<Image>(connection, STORAGE_ACTIONS.image, ref === undefined ? undefined : { pool: ref.pool, namespace: ref.namespace ?? '', image: ref.image });
  useFilling(answer.retry, answer.state === 'failed' || answer.data === undefined ? undefined : answer.data.header_read ? 0 : 1);
  return answer;
}

/** The buckets, with the stats that were read so far; the question is asked again while some are not. */
export function useBuckets(connection: CephConnection): Answer<BucketList> {
  const answer = useAnswer<BucketList>(connection, STORAGE_ACTIONS.buckets, {});
  useFilling(answer.retry, answer.state === 'failed' || answer.data === undefined ? undefined : answer.data.buckets.filter((bucket) => bucket.readable && !bucket.stats_read).length);
  return answer;
}

export function useBucket(connection: CephConnection, ref: BucketRef | undefined): Answer<Bucket> {
  const answer = useAnswer<Bucket>(connection, STORAGE_ACTIONS.bucket, ref === undefined ? undefined : { tenant: ref.tenant ?? '', bucket: ref.bucket });
  useFilling(answer.retry, answer.state === 'failed' || answer.data === undefined ? undefined : answer.data.stats_read ? 0 : 1);
  return answer;
}

export function useS3Users(connection: CephConnection, asked = true): Answer<UserList> {
  const answer = useAnswer<UserList>(connection, STORAGE_ACTIONS.users, asked ? {} : undefined);
  useFilling(answer.retry, answer.state === 'failed' || answer.data === undefined ? undefined : answer.data.users.filter((user) => !user.stats_read).length);
  return answer;
}

/** The totals of the images of one pool, for the pool page. Asked only for a pool that has the application rbd: nothing else would be read. */
export function usePoolImages(connection: CephConnection, pool: string | undefined): { readonly answer: Answer<ImageList>; readonly totals: PoolImages | undefined } {
  const answer = useImagePage(connection, pool === undefined ? undefined : { pool });
  return { answer, totals: answer.data?.pools.find((candidate) => candidate.pool === pool) };
}
