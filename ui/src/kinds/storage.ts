import type { Cell, IconName, PageLinkTarget } from '@omniviewdev/kit';
import type { DetailSection } from '@omniviewdev/runtime/ui/pages/v1';

import { formatBytes, formatCount, timeWords } from '../ceph';
import type { BucketRef, ImageRef, KnownPool } from '../data/useStorage';
import { IMAGES, told } from '../pages/storage/words';
import { pairs, text } from './cells';

// The three types of the storage explorer as the sidebar needs them. The explorer reads only when a page is opened (`data/useStorage.ts`), and its pages are their own; the host lists a kind from the store of what the pages read, while a page of it is open (`data/useListed.ts`), and finds those records by their ids (`storageTarget`).

export const IMAGE_TYPE = 'ceph::v1::RBDImage';
export const S3_BUCKET_TYPE = 'ceph::v1::S3Bucket';
export const S3_USER_TYPE = 'ceph::v1::S3User';

export const IMAGES_PAGE = 'list-rbd-image';
export const IMAGE_PAGE = 'detail-rbd-image';
export const S3_BUCKETS_PAGE = 'list-s3-bucket';
export const S3_BUCKET_PAGE = 'detail-s3-bucket';
export const S3_USERS_PAGE = 'list-s3-user';
export const S3_USER_PAGE = 'detail-s3-user';

export type ExplorerEntry = { readonly type: string; readonly label: string; readonly icon: IconName; readonly listPage: string; readonly keywords: readonly string[] };

/** The pages of the explorer in the order of the sidebar, after the pools. */
export const EXPLORER_ENTRIES: readonly ExplorerEntry[] = [
  { type: IMAGE_TYPE, label: 'Block images', icon: 'hard-drive', listPage: IMAGES_PAGE, keywords: ['rbd', 'image', 'disk', 'volume', 'snapshot'] },
  { type: S3_BUCKET_TYPE, label: 'S3 buckets', icon: 'package', listPage: S3_BUCKETS_PAGE, keywords: ['rgw', 'bucket', 'object', 'gateway', 'radosgw'] },
  { type: S3_USER_TYPE, label: 'S3 users', icon: 'users', listPage: S3_USERS_PAGE, keywords: ['rgw', 'user', 'owner', 'object', 'gateway', 'radosgw'] },
];

const only = (params: Record<string, string | undefined>): Record<string, string> => Object.fromEntries(Object.entries(params).filter((entry): entry is [string, string] => entry[1] !== undefined && entry[1] !== ''));

/** The page of one image, by pool, namespace and name. */
export const imageLink = (ref: ImageRef): PageLinkTarget => ({ page: IMAGE_PAGE, params: only({ pool: ref.pool, namespace: ref.namespace, image: ref.image }) });

/** The page of one bucket, by tenant and name. */
export const bucketLink = (ref: BucketRef): PageLinkTarget => ({ page: S3_BUCKET_PAGE, params: only({ tenant: ref.tenant, bucket: ref.bucket }) });

/** The page of one S3 user, by tenant and id. */
export const s3UserLink = (user: { readonly tenant: string; readonly id: string }): PageLinkTarget => ({ page: S3_USER_PAGE, params: only({ tenant: user.tenant, user: user.id }) });

/**
 * The page that shows a record of the explorer which the host found, from the id of the record (the ids of `pkg/plugin/storage.go`): `pool[/namespace]/image`,
 * `[tenant/]bucket` and `[tenant$]user`. An id that no page is addressed by opens nothing.
 */
export function storageTarget(type: string, id: string): PageLinkTarget | undefined {
  const parts = id.split('/');
  switch (type) {
    case IMAGE_TYPE: {
      const [pool = '', second = '', third] = parts;
      if (parts.length === 2) return pool === '' || second === '' ? undefined : { page: IMAGE_PAGE, params: { pool, image: second } };
      return parts.length === 3 && pool !== '' && second !== '' && third !== undefined && third !== '' ? { page: IMAGE_PAGE, params: { pool, namespace: second, image: third } } : undefined;
    }
    case S3_BUCKET_TYPE: {
      const [first = '', second = ''] = parts;
      if (id.startsWith('unreadable:')) return undefined;
      if (parts.length === 1) return first === '' ? undefined : { page: S3_BUCKET_PAGE, params: { bucket: first } };
      return parts.length === 2 && first !== '' && second !== '' ? { page: S3_BUCKET_PAGE, params: { tenant: first, bucket: second } } : undefined;
    }
    case S3_USER_TYPE: {
      // A user in a namespace (`tenant$ns$id`) and a user the plugin cannot read are not addressed by a page.
      const names = id.split('$');
      if (id.startsWith('unreadable:') || names.length > 2 || names.some((name) => name === '')) return undefined;
      return names.length === 1 ? { page: S3_USER_PAGE, params: { user: id } } : { page: S3_USER_PAGE, params: { tenant: names[0] ?? '', user: names[1] ?? '' } };
    }
    default:
      return undefined;
  }
}

/** The list of images of one pool. */
export const poolImagesLink = (pool: string, namespace?: string): PageLinkTarget => ({ page: IMAGES_PAGE, params: only({ pool, namespace }) });

/**
 * What the pool page says of the block images of a pool. Opening a pool page reads nothing of rbd: it counts the images only when a page of this window read them, and otherwise links to the images of the pool.
 */
export function poolImagesSection(pool: string, known: KnownPool | undefined): DetailSection {
  const link: Cell = { kind: 'ref', text: 'Block images of this pool', to: poolImagesLink(pool) };
  if (known === undefined) return pairs('images', 'Block images', [['Block images', link]]);
  const { totals, readAt } = known;
  const read: Cell = { kind: 'text', text: timeWords(readAt) ?? 'Not known', tip: 'When the block images page read these totals. Opening the pool reads nothing.' };
  const words = told(totals.part, IMAGES);
  if (words !== undefined && words.state !== 'partial') {
    return pairs('images', 'Block images', [['Block images', { kind: 'text', text: words.state === 'reading' || words.state === 'not-read' ? 'Not read yet' : words.title, tip: words.hint }], ['List', link]]);
  }
  const whole = totals.headers_read >= totals.images;
  return pairs('images', 'Block images', [
    ['Images', text(formatCount(totals.images))],
    ['Namespaces', text(formatCount(totals.namespaces))],
    ['Provisioned', whole ? text(formatBytes(totals.provisioned)) : { kind: 'text', text: `At least ${formatBytes(totals.provisioned)}`, tip: `Counted from the headers of ${formatCount(totals.headers_read)} of ${formatCount(totals.images)} images read so far.` }],
    ['In the trash', totals.trash_read ? text(formatCount(totals.trash)) : { kind: 'text', text: 'Not read', tip: 'The trash is read when the block images of this pool alone are listed.' }],
    ['Mirroring health', !totals.mirroring_read ? { kind: 'text', text: 'Not read', tip: 'Mirroring is read when the block images of this pool alone are listed and one of them is mirrored.' } : { kind: 'text', text: totals.mirroring, tip: 'The worst health that rbd mirror pool status reports. The mirroring mode of the pool is not read (rbd mirror pool info is never run, as it can name the peers); the page of a mirrored image shows its mode.' }],
    ['Read', read],
    ['Partly read', words === undefined ? undefined : { kind: 'text', text: words.title, tip: words.hint }],
    ['List', link],
  ]);
}
