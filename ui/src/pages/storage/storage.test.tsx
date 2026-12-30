import { LinkProvider } from '@omniviewdev/kit';
import type { DetailSection } from '@omniviewdev/runtime/ui/pages/v1';
import { cleanup, render, renderHook, screen } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, expect, test, vi } from 'vitest';

import { markGone, rememberPools, rowsOf, STORAGE_ACTIONS, useKnownPoolImages, withoutGone, type BucketPage, type Image, type ImagePage, type OpenedBucket, type OpenedImage, type UserList } from '../../data/useStorage';
import { poolImagesSection } from '../../kinds/storage';
import type { CephConnection } from '../../data/connection';
import answers from './answers.golden.json';
import { BucketBody, BucketsBody, measured } from './buckets';
import { ImageBody, ImagesBody } from './images';
import { ownerRef } from './owner';
import { StillReading, storageFailureWords } from './parts';
import { UserBody, UsersBody } from './users';

// Every answer here was made by the read actions of the backend (`pkg/plugin/storage_golden_test.go`): when a shape or a state changes there, these tests read the new answers. They name no real host, address or key.
afterEach(cleanup);

type Recorded = { readonly action: string; readonly input: Readonly<Record<string, unknown>>; readonly answer?: unknown; readonly code?: string };
const recorded = answers as unknown as Readonly<Record<string, Recorded>>;

function answerOf<T>(name: string, action: string): T {
  const r = recorded[name];
  if (r === undefined) throw new Error(`no recorded answer ${name}`);
  expect(r.action).toBe(action);
  if (r.answer === undefined) throw new Error(`${name} failed with ${r.code ?? ''}`);
  return r.answer as T;
}
const imagesOf = (name: string): ImagePage => answerOf<ImagePage>(`images.${name}`, STORAGE_ACTIONS.images);
const imageOf = (name: string): OpenedImage => answerOf<OpenedImage>(`image.${name}`, STORAGE_ACTIONS.image);
const bucketsOf = (name: string): BucketPage => answerOf<BucketPage>(`buckets.${name}`, STORAGE_ACTIONS.buckets);
const bucketOf = (name: string): OpenedBucket => answerOf<OpenedBucket>(`bucket.${name}`, STORAGE_ACTIONS.bucket);
const usersOf = (name: string): UserList => answerOf<UserList>(`users.${name}`, STORAGE_ACTIONS.users);

const inPage = (content: ReactNode) => render(<LinkProvider handler={{ hrefOf: () => '#', onOpen: () => {} }}>{content}</LinkProvider>);

const showImages = (data: ImagePage, over: { images?: readonly Image[]; searching?: string; more?: () => void } = {}) => {
  const images = over.images ?? data.images;
  return inPage(
    <ImagesBody data={data} images={images} total={Math.max(data.total, images.length)} draft="" onDraft={() => {}} onSearch={() => {}} searching={over.searching ?? ''} pool={undefined} onAllPools={undefined} more={over.more} loadingMore={false} />,
  );
};
/** The kit's table mounts only the rows it can show; jsdom has no height, so a test shows a few rows at a time. */
const few = <T,>(rows: readonly T[], pick: (row: T) => boolean): readonly T[] => rows.filter(pick).slice(0, 4);

const showBuckets = (data: BucketPage, searching = '', more?: () => void) =>
  inPage(<BucketsBody data={data} buckets={data.buckets} draft={searching} onDraft={() => {}} onSearch={() => {}} searching={searching} more={more} loadingMore={false} />);

test('every recorded answer is one the pages know: the actions they ask are the actions that answered', () => {
  const asked = new Set<string>(Object.values(STORAGE_ACTIONS));
  for (const [name, r] of Object.entries(recorded)) expect(asked.has(r.action), name).toBe(true);
  expect(new Set(Object.values(recorded).map((r) => r.action))).toEqual(asked);
});

test('block images: each state without rows says something of its own, and the words differ', () => {
  const titles = new Map<string, string>();
  for (const [name, title] of [
    ['off', 'Block images are off'],
    ['denied', 'Ceph refused the user of rbd'],
    ['missing', 'rbd is not installed where the commands run'],
    ['none', 'No pool stores block images'],
    ['reading', 'Reading block images'],
  ] as const) {
    const { unmount } = showImages(imagesOf(name));
    expect(screen.getByText(title), name).toBeInTheDocument();
    titles.set(name, title);
    unmount();
  }
  expect(new Set(titles.values()).size).toBe(titles.size);
});

test('block images: off names the cluster-file lines to add, and denied gives the reason of the reader', () => {
  const { unmount } = showImages(imagesOf('off'));
  expect(screen.getByLabelText('Lines to add to the cluster file').textContent).toBe('run:\n  rbd_user: omniview-rbd');
  unmount();
  showImages(imagesOf('denied'));
  expect(screen.queryByLabelText('Lines to add to the cluster file')).toBeNull();
  expect(screen.getByText(/cephx refused the rbd user/)).toBeInTheDocument();
});

test('block images: a partial list says what is left out, and a name the plugin does not read has no page', () => {
  const data = imagesOf('partial');
  showImages(data);
  expect(screen.getByText(/1 image name is not readable by the plugin/)).toBeInTheDocument();
  expect(screen.getByRole('link', { name: 'vm-100-disk-0' })).toBeInTheDocument();
  expect(screen.getByText('stray name')).toBeInTheDocument();
  expect(screen.queryByRole('link', { name: 'stray name' })).toBeNull();
});

test('block images: headers still being read are said, are not zero, and the page counts them', () => {
  const data = imagesOf('pending');
  expect(data.pending).toBeGreaterThan(0);
  showImages(data, { images: few(data.images, (image) => !image.header_read) });
  expect(screen.getByText(new RegExp(`headers of ${data.pending} images on this page are still being read`))).toBeInTheDocument();
  expect(screen.getAllByText('Not read yet').length).toBeGreaterThanOrEqual(1);
});

test('block images: a later page joins the first without repeating a row', () => {
  const first = imagesOf('pending');
  const next = imagesOf('next-page');
  expect(next.images.length).toBeGreaterThan(0);
  const rows = rowsOf('conn', 'image', [first, next], (list) => list.images);
  expect(rows.map((row) => row.id)).toEqual([...new Set([...first.images, ...next.images].map((image) => image.id))]);
});

test('block images: a search with no match is told apart from a cluster with no image', () => {
  showImages({ ...imagesOf('partial'), images: [], total: 0 }, { searching: 'zzz' });
  expect(screen.getByText('No block image matches')).toBeInTheDocument();
  expect(screen.queryByText('No block image exists')).toBeNull();
});

test('block images: 5,000 rows are one table of a few mounted rows, and the rest is one button away', () => {
  const data = imagesOf('partial');
  const model = data.images.find((image) => image.readable) as Image;
  const images = Array.from({ length: 5000 }, (_, i) => ({ ...model, id: `vms/vm-${i}-disk-0`, name: `vm-${i}-disk-0` }));
  const started = performance.now();
  showImages({ ...data, images, total: 7200, next_cursor: 'c' }, { more: () => {} });
  expect(performance.now() - started).toBeLessThan(5000);
  expect(screen.getAllByRole('row').length).toBeLessThan(400);
  expect(screen.getByText(/^5,000 of 7,200 listed/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: /Show more \(2,200 left\)/ })).toBeInTheDocument();
});

test('one image: an address is shown only when the answer has it', () => {
  const { unmount } = inPage(<ImageBody opened={imageOf('opened')} />);
  expect(screen.getByText('client.4182')).toBeInTheDocument();
  expect(screen.queryByText(/192\.0\.2\./)).toBeNull();
  expect(screen.getByText(/only with sensitive: true/)).toBeInTheDocument();
  unmount();
  inPage(<ImageBody opened={imageOf('sensitive')} />);
  expect(screen.getByText('192.0.2.11:0/1234')).toBeInTheDocument();
  expect(screen.queryByText(/only with sensitive: true/)).toBeNull();
});

test('one image: a part that cephx refused says why, and is not told as none', () => {
  const opened = imageOf('parts-denied');
  expect(opened.watchers.state).toBe('denied');
  inPage(<ImageBody opened={opened} />);
  expect(screen.queryByText('No client has this image open.')).toBeNull();
  expect(screen.getByText(opened.watchers.reason)).toBeInTheDocument();
});

test('one image: what the name suggests is said as a guess', () => {
  const opened = imageOf('opened');
  inPage(<ImageBody opened={opened} />);
  expect(screen.getByText(opened.looks_like_note)).toBeInTheDocument();
  expect(opened.looks_like_note).toMatch(/guess/);
});

test('one image: a gone image is a NOT_FOUND, and the lists of the window stop showing it', () => {
  expect(recorded['image.not-found']?.code).toBe('NOT_FOUND');
  expect(storageFailureWords({ code: 'NOT_FOUND', message: undefined, reason: undefined }, 'This image does not exist any more.')).toBe('This image does not exist any more.');
  const list = imagesOf('partial');
  const id = 'vms/vm-100-disk-0';
  const read = Date.parse(list.part.read_at);
  markGone('gone-test', 'image', id, read + 30_000);
  expect(withoutGone('gone-test', 'image', list.images, list.part.read_at).some((image) => image.id === id)).toBe(false);
  expect(withoutGone('other-connection', 'image', list.images, list.part.read_at).some((image) => image.id === id)).toBe(true);
  // A list read after the mark names what exists.
  const later = new Date(read + 120_000).toISOString();
  expect(withoutGone('gone-test', 'image', list.images, later).some((image) => image.id === id)).toBe(true);
});

test('the failures of these pages speak of the storage commands, never of the OSD map', () => {
  for (const code of ['UNAVAILABLE', 'FORBIDDEN', 'UNSUPPORTED', 'TIMEOUT']) {
    const words = storageFailureWords({ code, message: 'x', reason: undefined }, 'gone');
    expect(words, code).not.toMatch(/OSD map|CRUSH/);
  }
  expect(storageFailureWords({ code: 'UNAVAILABLE', message: 'x', reason: 'The plugin runs at most 30 rbd and radosgw-admin commands a minute.' }, 'gone')).toMatch(/30 rbd and radosgw-admin/);
});

test('S3 buckets: no gateway is one quiet line, and is not an error or an empty list', () => {
  showBuckets(bucketsOf('no-gateway'));
  expect(screen.getByText('This cluster has no object gateway')).toBeInTheDocument();
  expect(screen.queryByText('No bucket exists')).toBeNull();
  expect(screen.queryByText(/refused/)).toBeNull();
});

test('S3 buckets: a gateway with no bucket says that none exist', () => {
  showBuckets(bucketsOf('empty'));
  expect(screen.getByText('No bucket exists')).toBeInTheDocument();
});

test('S3 buckets: off, denied and a missing program are three different pages', () => {
  const off = showBuckets(bucketsOf('off'));
  expect(screen.getByLabelText('Lines to add to the cluster file').textContent).toBe('run:\n  rgw_user: omniview-rgw');
  off.unmount();
  const denied = showBuckets(bucketsOf('denied'));
  expect(screen.getByText('Ceph refused the user of radosgw-admin')).toBeInTheDocument();
  expect(screen.getByText(/refused by cephx/)).toBeInTheDocument();
  denied.unmount();
  showBuckets(bucketsOf('missing'));
  expect(screen.getByText('radosgw-admin is not installed where the commands run')).toBeInTheDocument();
});

test('S3 buckets: stats not read yet are not zero, and are counted', () => {
  const data = bucketsOf('pending');
  showBuckets({ ...data, buckets: few(data.buckets, (bucket) => bucket.readable && !bucket.stats_read) });
  expect(screen.getAllByText('Not read yet').length).toBeGreaterThanOrEqual(1);
  expect(screen.getByText(new RegExp(`stats of ${data.pending} buckets are still being read`))).toBeInTheDocument();
});

test('S3 buckets: public in each form, a reshard in progress and an indexless bucket each have their words', () => {
  const data = bucketsOf('read');
  const first = showBuckets({ ...data, buckets: few(data.buckets, (bucket) => ['acl', 'policy', 'authenticated', 'unknown'].includes(bucket.public) && bucket.readable) });
  expect(screen.getByText('Public by ACL')).toBeInTheDocument();
  expect(screen.getByText('Public by policy')).toBeInTheDocument();
  expect(screen.getByText('Any gateway user')).toBeInTheDocument();
  expect(screen.getAllByText('Not known').length).toBeGreaterThanOrEqual(1);
  first.unmount();
  showBuckets({ ...data, buckets: few(data.buckets, (bucket) => bucket.reshard !== '' || bucket.fill_status === 'indexless') });
  expect(screen.getByText('Resharding')).toBeInTheDocument();
  expect(screen.getByText('Reshard queued')).toBeInTheDocument();
  expect(screen.getByText('Indexless')).toBeInTheDocument();
});

test('S3 buckets: a list of more than one page shows the first and the button for the rest', () => {
  const data = bucketsOf('paged');
  expect(data.next_cursor).not.toBe('');
  showBuckets(data, '', () => {});
  expect(screen.getByText(new RegExp(`${data.buckets.length} of ${data.total} buckets`))).toBeInTheDocument();
  expect(screen.getByRole('button', { name: new RegExp(`Show more \\(${data.total - data.buckets.length} left\\)`) })).toBeInTheDocument();
});

test('S3 buckets: the search is the gateway\'s, and a miss says so', () => {
  const data = bucketsOf('search');
  showBuckets(data, 'acme');
  expect(screen.getByRole('link', { name: 'photos' })).toBeInTheDocument();
  cleanup();
  showBuckets({ ...data, buckets: [], total: 0 }, 'nothing');
  expect(screen.getByText('No bucket matches')).toBeInTheDocument();
});

test('one bucket: why it is public, or why that is not known, is said', () => {
  for (const [name, words] of [
    ['public-acl', 'This bucket is public'],
    ['public-policy', 'This bucket is public'],
    ['authenticated', 'Every user of the gateway: an ACL grants all authenticated users access'],
    ['public-unknown', 'Not known'],
    ['private', 'Not public by the bucket ACL or policy'],
  ] as const) {
    const opened = bucketOf(name);
    const { unmount } = inPage(<BucketBody opened={opened} />);
    expect(screen.getByText(words), name).toBeInTheDocument();
    expect(screen.getAllByText(opened.public_why).length, name).toBeGreaterThanOrEqual(1);
    unmount();
  }
});

test('one bucket: a reshard in progress, an indexless bucket and a part that is not whole', () => {
  const resharding = inPage(<BucketBody opened={bucketOf('resharding')} />);
  expect(screen.getByText('In progress')).toBeInTheDocument();
  resharding.unmount();
  const indexless = inPage(<BucketBody opened={bucketOf('indexless')} />);
  expect(screen.getByText(/Indexless: the bucket has no index/)).toBeInTheDocument();
  // Its stats say 0 and 0, which measure nothing: size and objects are not known, never 0.
  expect(screen.getAllByText(/^Not known: the bucket has no index here/)).toHaveLength(2);
  expect(screen.queryByText('0 B')).toBeNull();
  indexless.unmount();
  const denied = inPage(<BucketBody opened={bucketOf('denied')} />);
  expect(screen.getByText('Ceph refused the user of radosgw-admin')).toBeInTheDocument();
  denied.unmount();
  const off = inPage(<BucketBody opened={bucketOf('off')} />);
  expect(screen.getByLabelText('Lines to add to the cluster file')).toBeInTheDocument();
  off.unmount();
  inPage(<BucketBody opened={bucketOf('no-gateway')} />);
  expect(screen.getByText('This cluster has no object gateway')).toBeInTheDocument();
  expect(recorded['bucket.not-found']?.code).toBe('NOT_FOUND');
});

test('one bucket: the owner links to its user in the format the gateway writes', () => {
  const opened = bucketOf('private');
  expect(opened.bucket?.owner).toBe('acme$bob');
  inPage(<BucketBody opened={opened} />);
  expect(screen.getByRole('link', { name: 'acme$bob' })).toBeInTheDocument();
  expect(ownerRef('acme$bob')).toEqual({ kind: 'user', tenant: 'acme', id: 'bob' });
  expect(ownerRef('alice')).toEqual({ kind: 'user', tenant: '', id: 'alice' });
  expect(ownerRef('acme$ns$bob').kind).toBe('namespaced');
  expect(ownerRef('$ns$bob').kind).toBe('namespaced');
  expect(ownerRef('RGW12345678901234567').kind).toBe('account');
});

test('S3 users: each state has its own words, and the list says that keys are never read', () => {
  const off = inPage(<UsersBody data={usersOf('off')} query="" onQuery={() => {}} />);
  expect(screen.getByLabelText('Lines to add to the cluster file')).toBeInTheDocument();
  off.unmount();
  const denied = inPage(<UsersBody data={usersOf('denied')} query="" onQuery={() => {}} />);
  expect(screen.getByText(/users\.uid/)).toBeInTheDocument();
  denied.unmount();
  const none = inPage(<UsersBody data={usersOf('no-gateway')} query="" onQuery={() => {}} />);
  expect(screen.getByText('This cluster has no object gateway')).toBeInTheDocument();
  none.unmount();
  const pending = usersOf('pending');
  const waiting = inPage(<UsersBody data={pending} query="" onQuery={() => {}} />);
  expect(screen.getByText(new RegExp(`use of ${pending.pending} users is still being read`))).toBeInTheDocument();
  waiting.unmount();
  inPage(<UsersBody data={usersOf('read')} query="" onQuery={() => {}} />);
  expect(screen.getByRole('link', { name: 'alice' })).toBeInTheDocument();
  expect(screen.getByText(/never runs the command that prints keys/)).toBeInTheDocument();
});

test('one S3 user, real Ceph 19.2.9: its buckets are those of bucket limit check and those whose stats name it, the bucket without an index too', () => {
  const alice = usersOf('real-19.2.9').users.find((candidate) => candidate.id === 'sbx-alice');
  const list = bucketsOf('real-19.2.9-alice');
  if (alice === undefined) throw new Error('the recorded users changed');
  // bucket limit check leaves out the bucket without an index; its stats name the owner.
  expect(alice.bucket_ids).not.toContain('sbx-indexless');
  expect(list.buckets.find((bucket) => bucket.id === 'sbx-indexless')?.owner).toBe('sbx-alice');
  const owned = new Set([...alice.bucket_ids, ...list.buckets.filter((bucket) => bucket.owner === 'sbx-alice').map((bucket) => bucket.id)]);
  expect(owned.size).toBe(12);
  const { unmount } = inPage(<UserBody user={alice} buckets={{ list: list.buckets, why: undefined, ownersUnknown: list.owners_unknown, more: list.next_cursor !== '' }} />);
  // The table draws its rows lazily; the count of the user and the card count the union.
  expect(screen.getAllByText('12')).toHaveLength(2);
  unmount();
  // Before the bucket list is read, the count is a lower bound.
  inPage(<UserBody user={alice} buckets={undefined} />);
  expect(screen.getByText(`At least ${alice.bucket_ids.length}`)).toBeInTheDocument();
  expect(screen.queryByText('This user owns no bucket.')).toBeNull();
});

test('one S3 user that owns only a bucket without an index: never "owns no bucket", and owners not known yet stay said', () => {
  const alice = usersOf('real-19.2.9').users.find((candidate) => candidate.id === 'sbx-alice')!;
  const lone = { ...alice, buckets: 0, bucket_ids: [] };
  const indexless = bucketsOf('real-19.2.9-alice').buckets.filter((bucket) => bucket.id === 'sbx-indexless');
  const shown = inPage(<UserBody user={lone} buckets={{ list: indexless, why: undefined, ownersUnknown: 0 }} />);
  expect(screen.getByRole('link', { name: 'sbx-indexless' })).toBeInTheDocument();
  expect(screen.queryByText('This user owns no bucket.')).toBeNull();
  shown.unmount();
  const pending = bucketsOf('pending');
  expect(pending.owners_unknown).toBeGreaterThan(0);
  const waiting = inPage(<UserBody user={alice} buckets={{ list: [], why: undefined, ownersUnknown: pending.owners_unknown }} />);
  expect(screen.queryByText('This user owns no bucket.')).toBeNull();
  expect(screen.getByText(new RegExp(`owner of ${pending.owners_unknown} buckets are not known yet`))).toBeInTheDocument();
  expect(screen.getByText(`At least ${alice.bucket_ids.length}`)).toBeInTheDocument();
  waiting.unmount();
  const empty = inPage(<UserBody user={lone} buckets={{ list: [], why: undefined, ownersUnknown: 0 }} />);
  expect(screen.getByText('This user owns no bucket.')).toBeInTheDocument();
  empty.unmount();
  inPage(<UserBody user={alice} buckets={{ list: [], why: 'Ceph refused the user.' }} />);
  expect(screen.getByText(/The bucket list could not be read: Ceph refused the user\./)).toBeInTheDocument();
  expect(screen.queryByText('This user owns no bucket.')).toBeNull();
});

test('the bucket list and the page of a user: an indexless bucket has no size, and the use of its owner says it leaves it out', () => {
  const list = bucketsOf('real-19.2.9-alice');
  const indexless = list.buckets.find((bucket) => bucket.id === 'sbx-indexless')!;
  expect(indexless.size_known).toBe(false);
  expect(measured(indexless, '0 B')).toMatchObject({ text: 'Not known' });
  const alice = usersOf('real-19.2.9').users.find((candidate) => candidate.id === 'sbx-alice')!;
  inPage(<UserBody user={alice} buckets={{ list: [indexless], why: undefined, ownersUnknown: 0 }} />);
  // Used and Objects both say it.
  expect(screen.getAllByText(/without 1 bucket without an index, whose size the gateway does not count/).length).toBeGreaterThanOrEqual(2);
});

test('one S3 user and a cut bucket list: never "owns no bucket"', () => {
  const alice = usersOf('real-19.2.9').users.find((candidate) => candidate.id === 'sbx-alice')!;
  const lone = { ...alice, buckets: 0, bucket_ids: [] };
  inPage(<UserBody user={lone} buckets={{ list: [], why: undefined, ownersUnknown: 0, cut: 'Only the first 2000 buckets were listed.' }} />);
  expect(screen.queryByText('This user owns no bucket.')).toBeNull();
  expect(screen.getByText(/The bucket list is not complete, so this user may own more: Only the first 2000/)).toBeInTheDocument();
  expect(screen.getByText('Not known')).toBeInTheDocument();
});

test('a page that stopped asking says so and reads again on demand', async () => {
  const again = vi.fn();
  inPage(<StillReading text="The stats of 3 buckets are still being read." stopped={again} />);
  expect(screen.getByText(/stopped asking/)).toBeInTheDocument();
  screen.getByRole('button', { name: 'Read again' }).click();
  expect(again).toHaveBeenCalledTimes(1);
});

test('S3 buckets: a search by owner while owners are not known says so, and is not "no match"', () => {
  const data = bucketsOf('pending');
  showBuckets({ ...data, buckets: [], total: 0 }, 'nobody');
  expect(screen.getByText('No bucket matches so far')).toBeInTheDocument();
  expect(screen.queryByText('No bucket matches')).toBeNull();
});

test('the pool page reads nothing: it counts the images that a page read, with when, and else links to them', () => {
  const text = (value: DetailSection) => JSON.stringify(value);
  const unread = text(poolImagesSection('vms', undefined));
  expect(unread).toContain('Block images of this pool');
  expect(unread).not.toContain('"Images"');
  const page = imagesOf('pending');
  const pending = page.pools[0];
  if (pending === undefined) throw new Error('the recorded pools changed');
  const counted = text(poolImagesSection('vms', { totals: pending, readAt: page.part.read_at }));
  expect(counted).toContain('"Images"');
  expect(counted).toContain('At least');
  expect(counted).toContain('"Read"');
  // The trash of an answer of every pool was not read: "Not read", never 0.
  expect(pending.trash_read).toBe(false);
  expect(counted).toContain('Not read');
  expect(counted).not.toMatch(/"In the trash".{0,80}"0"/);
  const denied = imagesOf('denied').pools[0];
  if (denied !== undefined) expect(text(poolImagesSection('vms', { totals: denied, readAt: '' }))).toContain('Ceph refused the user of rbd');
});

test('a trash that an answer did not read does not overwrite a count that an earlier answer read', () => {
  const one = imagesOf('next-page').pools[0];
  const all = imagesOf('pending').pools[0];
  if (one === undefined || all === undefined) throw new Error('the recorded pools changed');
  expect(one.trash_read).toBe(true);
  rememberPools('keep-test', [one], '2026-12-29T12:00:00Z');
  rememberPools('keep-test', [all], '2026-12-29T12:01:00Z');
  const { result } = renderHook(() => useKnownPoolImages({ connection: 'keep-test' } as CephConnection, 'vms'));
  expect(result.current?.totals.trash_read).toBe(true);
  expect(result.current?.totals.trash).toBe(one.trash);
  expect(result.current?.readAt).toBe('2026-12-29T12:01:00Z');
});

