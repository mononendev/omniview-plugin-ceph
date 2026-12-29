import { LinkProvider } from '@omniviewdev/kit';
import type { DetailSection } from '@omniviewdev/runtime/ui/pages/v1';
import { cleanup, render, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, expect, test } from 'vitest';

import type { Bucket, BucketList, Gateway, Image, ImageList, PoolImages, S3User, StoragePart, StorageState, UserList } from '../../data/useStorage';
import { poolImagesSection } from '../../kinds/storage';
import { BucketBody, BucketsBody } from './buckets';
import { ImageBody, ImagesBody } from './images';
import { UserBody, UsersBody } from './users';
import { IMAGES, told } from './words';

// The fixtures name no real host, address or key.
afterEach(cleanup);

const part = (state: StorageState, reason = ''): StoragePart => ({ state, reason, read_at: '' });
const inPage = (content: ReactNode) => render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}>{content}</LinkProvider>);

const image = (name: string, over: Partial<Image> = {}): Image => ({
  id: `rbd/${name}`, pool: 'rbd', namespace: '', name, image_id: `id-${name}`, readable: true, header_read: true, size: 10 << 30, used: { state: 'measured', bytes: 2 << 30, why: '' },
  object_size: 4 << 20, format: 2, features: ['layering'], flags: [], data_pool: '', created: '', modified: '', snapshots: 0, newest_snapshot: '', children: [], children_read: false, snapshot_list: [],
  watchers: [], watchers_read: false, looks_like: '', guest: 0, ...over,
});
const pool = (over: Partial<PoolImages> = {}): PoolImages => ({ pool: 'rbd', namespaces: 0, images: 1, provisioned: 10 << 30, headers_read: 1, trash: 0, mirroring: '', trash_list: [], part: part('ok'), ...over });
const list = (over: Partial<ImageList> = {}): ImageList => ({ part: part('ok'), pools: [pool()], images: [image('disk-1')], total: 1, next_cursor: '', ...over });

const showImages = (data: ImageList, over: { images?: readonly Image[]; searching?: string; more?: () => void } = {}) => {
  const images = over.images ?? data.images;
  return inPage(
    <ImagesBody data={data} images={images} total={Math.max(data.total, images.length)} draft="" onDraft={() => {}} onSearch={() => {}} searching={over.searching ?? ''} pool={undefined} onAllPools={undefined} more={over.more} loadingMore={false} />,
  );
};

test('block images: each state that has no rows says something of its own, and the words differ', () => {
  const titles = new Map<string, string>();
  for (const state of ['off', 'denied', 'missing', 'unsupported', 'failed', 'none', 'reading'] as const) {
    const { unmount } = showImages(list({ part: part(state, `reason of ${state}`), pools: [], images: [], total: 0 }));
    const heading = screen.getAllByText(/./).find((node) => node.textContent === told(part(state, `reason of ${state}`), IMAGES)?.title);
    expect(heading, state).toBeDefined();
    titles.set(state, heading?.textContent ?? '');
    unmount();
  }
  expect(new Set(titles.values()).size).toBe(titles.size);
});

test('block images: off names the cluster-file lines to add, and no other state does', () => {
  const { unmount } = showImages(list({ part: part('off'), pools: [], images: [], total: 0 }));
  expect(screen.getByLabelText('Lines to add to the cluster file').textContent).toBe('run:\n  rbd_user: omniview-rbd');
  expect(screen.getByText(/names no cephx user for rbd/)).toBeInTheDocument();
  unmount();
  showImages(list({ part: part('denied', 'The user may not read pool rbd.'), pools: [], images: [], total: 0 }));
  expect(screen.queryByLabelText('Lines to add to the cluster file')).toBeNull();
  expect(screen.getByText(/The user may not read pool rbd\./)).toBeInTheDocument();
  expect(screen.getByText('Ceph refused the user of rbd')).toBeInTheDocument();
});

test('block images: a missing program, a missing right and an empty cluster are three different pages', () => {
  const { unmount } = showImages(list({ part: part('missing', 'rbd: command not found'), images: [], total: 0 }));
  expect(screen.getByText('rbd is not installed where the commands run')).toBeInTheDocument();
  unmount();
  const second = showImages(list({ part: part('none'), pools: [], images: [], total: 0 }));
  expect(screen.getByText('No pool stores block images')).toBeInTheDocument();
  second.unmount();
  showImages(list({ images: [], total: 0, pools: [pool({ images: 0, headers_read: 0 })] }));
  expect(screen.getByText('No block image exists')).toBeInTheDocument();
  expect(screen.queryByText('No pool stores block images')).toBeNull();
});

test('block images: a partial list says which pool is left out and why, above the rows', () => {
  showImages(list({ part: part('partial', 'The pool backup was not readable.'), pools: [pool(), pool({ pool: 'backup', part: part('denied', 'cephx refused it') })] }));
  expect(screen.getByText('The pool backup was not readable.')).toBeInTheDocument();
  expect(screen.getByText(/Pool backup: ceph refused the user of rbd/)).toBeInTheDocument();
  expect(screen.getByText(/cephx refused it/)).toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'disk-1' })).toBeInTheDocument();
});

test('block images: rows that were read before a failure stay, under the reason', () => {
  showImages(list({ part: part('failed', 'The monitors did not answer.') }));
  expect(screen.getByText('Block images could not be read')).toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'disk-1' })).toBeInTheDocument();
});

test('block images: a header that was not read is not shown as a size, and a used size that was not measured says so', () => {
  const unreadImage = image('cold', { header_read: false, size: 0, snapshots: 0 });
  const unmeasured = image('warm', { used: { state: 'not-measured', bytes: 0, why: 'fast-diff is off: measuring would read every object' } });
  showImages(list({ images: [unreadImage, unmeasured], total: 2, pools: [pool({ images: 2, headers_read: 1 })] }));
  expect(screen.getAllByText('Not read yet').length).toBeGreaterThanOrEqual(1);
  expect(screen.getByText('Not measured')).toBeInTheDocument();
  expect(screen.queryByText('0 B')).toBeNull();
});

test('block images: a name that the plugin does not read has no page', () => {
  showImages(list({ images: [image('odd name', { readable: false })], total: 1 }));
  expect(screen.getByText('odd name')).toBeInTheDocument();
  expect(screen.queryByRole('link', { name: 'odd name' })).toBeNull();
});

test('block images: a search with no match is told apart from a cluster with no image', () => {
  showImages(list({ images: [], total: 0 }), { searching: 'zzz' });
  expect(screen.getByText('No block image matches')).toBeInTheDocument();
  expect(screen.queryByText('No block image exists')).toBeNull();
});

test('block images: 5,000 rows are one table of a few mounted rows, and the rest is one button away', () => {
  const images = Array.from({ length: 5000 }, (_, i) => image(`vm-${i}-disk-0`));
  const started = performance.now();
  showImages(list({ images, total: 7200, pools: [pool({ images: 7200, headers_read: 5000 })], next_cursor: 'c' }), { more: () => {} });
  expect(performance.now() - started).toBeLessThan(5000);
  expect(screen.getAllByRole('row').length).toBeLessThan(400);
  expect(screen.getByText('5,000 of 7,200 listed')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: /Show more \(2,200 left\)/ })).toBeInTheDocument();
});

test('one image: an address is shown only when the answer has it, and what was not read is not told as none', () => {
  const { unmount } = inPage(<ImageBody image={image('disk-1', { watchers_read: true, watchers: [{ client: 'client.4100', address: '' }] })} />);
  expect(screen.getByText('client.4100')).toBeInTheDocument();
  expect(screen.queryByText(/:0\/|\d+\.\d+\.\d+\.\d+/)).toBeNull();
  expect(screen.getByText('Not read yet', { selector: 'dd, p, span, div' })).toBeInTheDocument();
  unmount();
  inPage(<ImageBody image={image('disk-1', { watchers_read: true, watchers: [{ client: 'client.4100', address: '192.0.2.7:0/123' }] })} />);
  expect(screen.getByText('192.0.2.7:0/123')).toBeInTheDocument();
});

test('one image: no watcher is said when it was read, and a flag of ceph is a warning', () => {
  inPage(<ImageBody image={image('disk-1', { watchers_read: true, flags: ['object map invalid'], used: { state: 'not-measured', bytes: 0, why: 'the object map is invalid' } })} />);
  expect(screen.getByText('No client has this image open.')).toBeInTheDocument();
  expect(screen.getByText('Ceph marks this image')).toBeInTheDocument();
  expect(screen.getByText('Not measured: the object map is invalid')).toBeInTheDocument();
});

test('one image: the header that is still being read is told once', () => {
  inPage(<ImageBody image={image('disk-1', { header_read: false })} />);
  expect(screen.getByText(/header of this image is still being read/)).toBeInTheDocument();
});

const gateway = (over: Partial<Gateway> = {}): Gateway => ({ part: part('ok'), present: true, daemons: 1, realms: [], zonegroups: ['default'], zones: ['default'], zone: 'default', ...over });
const bucket = (name: string, over: Partial<Bucket> = {}): Bucket => ({
  id: name, name, tenant: '', owner: 'alice', readable: true, stats_read: true, bytes: 5 << 20, objects: 12, quota: { enabled: false, max_bytes: -1, max_objects: -1, fill: -1 }, created: '', placement: 'default-placement', zonegroup: 'default',
  shards: 11, fill_status: 'OK', reshard: '', versioning: 'off', object_lock: false, public: 'no', ...over,
});
const buckets = (over: Partial<BucketList> = {}): BucketList => ({ part: part('ok'), gateway: gateway(), buckets: [bucket('photos')], ...over });
const showBuckets = (data: BucketList, query = '') => inPage(<BucketsBody data={data} query={query} onQuery={() => {}} />);

test('S3 buckets: no gateway is one quiet line, and is not an error or an empty list', () => {
  showBuckets(buckets({ buckets: [], gateway: gateway({ part: part('none'), present: false, daemons: 0 }) }));
  expect(screen.getByText('This cluster has no object gateway')).toBeInTheDocument();
  expect(screen.queryByText('No bucket exists')).toBeNull();
  expect(screen.queryByText(/refused/)).toBeNull();
});

test('S3 buckets: a gateway that is there with no bucket says that none exist', () => {
  showBuckets(buckets({ buckets: [] }));
  expect(screen.getByText('No bucket exists')).toBeInTheDocument();
});

test('S3 buckets: off shows the rgw line, denied shows the reason, and the two differ from a missing program', () => {
  const off = showBuckets(buckets({ part: part('off'), buckets: [] }));
  expect(screen.getByLabelText('Lines to add to the cluster file').textContent).toBe('run:\n  rgw_user: omniview-rgw');
  off.unmount();
  const denied = showBuckets(buckets({ part: part('denied', 'cephx: access denied on pool .rgw.root'), buckets: [] }));
  expect(screen.getByText('Ceph refused the user of radosgw-admin')).toBeInTheDocument();
  expect(screen.getByText(/access denied on pool \.rgw\.root/)).toBeInTheDocument();
  denied.unmount();
  showBuckets(buckets({ part: part('missing', 'radosgw-admin: not found'), buckets: [] }));
  expect(screen.getByText('radosgw-admin is not installed where the commands run')).toBeInTheDocument();
});

test('S3 buckets: stats that were not read are not zero, and a public bucket is said', () => {
  showBuckets(buckets({ buckets: [bucket('cold', { stats_read: false, bytes: 0, objects: 0 }), bucket('open', { public: 'acl' }), bucket('mystery', { public: 'unknown' })] }));
  expect(screen.getAllByText('Not read yet').length).toBeGreaterThanOrEqual(1);
  expect(screen.getByText('Public by ACL')).toBeInTheDocument();
  expect(screen.getByText('Not read')).toBeInTheDocument();
  expect(screen.queryByText('0 B')).toBeNull();
});

test('S3 buckets: a partial list says what is missing, with the rows', () => {
  showBuckets(buckets({ part: part('partial', 'Two bucket names are not readable by the plugin.') }));
  expect(screen.getByText('Two bucket names are not readable by the plugin.')).toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'photos' })).toBeInTheDocument();
});

test('S3 buckets: the search filters by name or owner, and a miss says so', () => {
  showBuckets(buckets({ buckets: [bucket('photos'), bucket('logs', { owner: 'bob' })] }), 'bob');
  expect(screen.queryByRole('link', { name: 'photos' })).toBeNull();
  expect(screen.getByRole('link', { name: 'logs' })).toBeInTheDocument();
  cleanup();
  showBuckets(buckets(), 'nothing');
  expect(screen.getByText('No bucket matches')).toBeInTheDocument();
});

test('one bucket: public, reshard and unread stats are told', () => {
  inPage(<BucketBody bucket={bucket('open', { public: 'policy', reshard: 'needed' })} />);
  expect(screen.getByText('This bucket is public')).toBeInTheDocument();
  expect(screen.getByText(/Needed: the shards hold more than their limit/)).toBeInTheDocument();
  cleanup();
  inPage(<BucketBody bucket={bucket('cold', { stats_read: false })} />);
  expect(screen.getByText(/stats of this bucket are still being read/)).toBeInTheDocument();
});

const user = (id: string, over: Partial<S3User> = {}): S3User => ({ id, tenant: '', buckets: 2, stats_read: true, bytes: 1 << 20, objects: 4, last_sync: '', ...over });
const users = (over: Partial<UserList> = {}): UserList => ({ part: part('ok'), users: [user('alice')], ...over });

test('S3 users: each state has its own words, and the list says that keys are never read', () => {
  const off = inPage(<UsersBody data={users({ part: part('off'), users: [] })} query="" onQuery={() => {}} />);
  expect(screen.getByLabelText('Lines to add to the cluster file').textContent).toContain('rgw_user: omniview-rgw');
  off.unmount();
  const none = inPage(<UsersBody data={users({ users: [] })} query="" onQuery={() => {}} />);
  expect(screen.getByText('No S3 user exists')).toBeInTheDocument();
  none.unmount();
  inPage(<UsersBody data={users()} query="" onQuery={() => {}} />);
  expect(screen.getByRole('link', { name: 'alice' })).toBeInTheDocument();
  expect(screen.getByText(/never runs the command that prints keys/)).toBeInTheDocument();
});

test('one S3 user: the buckets it owns are listed, and why they could not be is said', () => {
  const tenant = user('carol', { tenant: 'acme' });
  const owned = bucket('reports', { tenant: 'acme', owner: 'acme$carol' });
  const { unmount } = inPage(<UserBody user={tenant} buckets={{ list: [owned, bucket('other')], why: undefined }} />);
  expect(screen.getByRole('link', { name: 'reports' })).toBeInTheDocument();
  expect(screen.queryByRole('link', { name: 'other' })).toBeNull();
  unmount();
  inPage(<UserBody user={tenant} buckets={{ list: [], why: 'Ceph refused the user.' }} />);
  expect(screen.getByText('The buckets could not be listed: Ceph refused the user.')).toBeInTheDocument();
});

test('the pool page says why the images of a pool are not counted, and counts them when they are', () => {
  const section = (state: StorageState, over: Partial<PoolImages> = {}) => poolImagesSection({ state: 'ready', message: undefined, totals: pool({ part: part(state, 'a reason'), ...over }) });
  const text = (value: DetailSection) => JSON.stringify(value);
  expect(text(section('off'))).toContain('Block images are off');
  expect(text(section('denied'))).toContain('Ceph refused the user of rbd');
  expect(text(section('ok', { images: 7, headers_read: 7 }))).toContain('"Images"');
  expect(text(section('ok', { images: 7, headers_read: 3, provisioned: 1 << 30 }))).toContain('At least 1.00 GiB');
  expect(text(poolImagesSection({ state: 'loading', message: undefined, totals: undefined }))).toContain('Reading');
  expect(text(poolImagesSection({ state: 'failed', message: 'the node refused', totals: undefined }))).toContain('Could not be read');
});
