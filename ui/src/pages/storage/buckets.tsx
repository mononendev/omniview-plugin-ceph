import { Button, CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, type Cell, type DataTableColumn, type KeyValueRow } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useEffect, useState, type ReactNode } from 'react';

import { counted, formatBytes, formatCount, formatPercent, timeWords } from '../../ceph';
import { rowsOf, STORAGE_ACTIONS, useBucket, useBucketPage, usePages, type Bucket, type BucketPage, type Gateway, type OpenedBucket } from '../../data/useStorage';
import { useCluster } from '../../data/useCluster';
import { useListed } from '../../data/useListed';
import { status, text } from '../../kinds/cells';
import { S3_BUCKET_TYPE, bucketLink, s3UserLink, S3_BUCKETS_PAGE } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { MorePage, NoteView, readWords, StorageAnswered, StorageFrame, ToldView, StillReading } from './parts';
import local from './storage.module.css';
import { BUCKETS, told } from './words';
import { ownerRef } from './owner';

const TITLE = 'S3 buckets';
const SEARCH_DELAY = 500;

const cell = (view: Cell): ReactNode => <CellView cell={view} />;
const NOT_READ_YET: Cell = { kind: 'text', text: 'Not read yet', tip: 'The stats of the buckets are read in rounds. This page asks again.' };
const UNREADABLE: Cell = { kind: 'text', text: 'Not read', tip: 'The name is not readable by the plugin: it is never put in a command, so its stats are not read.' };
/** What a value of the stats is while there are none: not read yet, or never for a name the plugin does not read. */
const notRead = (bucket: Bucket): Cell => (bucket.readable ? NOT_READ_YET : UNREADABLE);

/** The name of a bucket with its tenant, as the gateway names it. */
export const bucketName = (bucket: Pick<Bucket, 'tenant' | 'name'>): string => (bucket.tenant === '' ? bucket.name : `${bucket.tenant}/${bucket.name}`);

/** Why a bucket without an index has no size: the gateway counts neither its bytes nor its objects. */
export const NO_INDEX_SIZE = 'The bucket has no index here, so the gateway counts neither its size nor its objects.';
const NOT_KNOWN_SIZE: Cell = { kind: 'text', text: 'Not known', tip: NO_INDEX_SIZE };

/** A size or a count of the stats of a bucket, or why it is not there. */
export const measured = (bucket: Bucket, value: string): Cell => (!bucket.stats_read ? notRead(bucket) : !bucket.size_known ? NOT_KNOWN_SIZE : text(value));

/** How full the quota is, or that there is none. */
function quotaCell(bucket: Bucket): Cell {
  if (!bucket.stats_read) return notRead(bucket);
  const { quota } = bucket;
  if (quota.enabled && !bucket.size_known) return NOT_KNOWN_SIZE;
  if (!quota.enabled || quota.fill < 0) return text('No quota');
  return { kind: 'text', text: `${formatPercent(100 * quota.fill)} of the quota`, ...(quota.fill >= 1 ? { tip: 'The bucket has reached its quota.' } : {}) };
}

/** Whether anyone may read the bucket without a key. "unknown" is not "no". */
function publicCell(bucket: Bucket): Cell {
  switch (bucket.public) {
    case 'acl':
      return status('Public by ACL', 'attention', 'An ACL grants access to all users.');
    case 'policy':
      return status('Public by policy', 'attention', 'A bucket policy names every principal.');
    case 'authenticated':
      return status('Any gateway user', 'info', 'An ACL grants every authenticated user of the gateway a right on this bucket; the page of the bucket says which, and whether they can open it to the world.');
    case 'no':
      return { kind: 'text', text: 'Not by the bucket', tip: 'Neither the bucket ACL nor the bucket policy lets everybody in; the page of the bucket says what they grant. The ACLs of single objects are not read.' };
    default:
      return bucket.stats_read ? { kind: 'text', text: 'Not known', tip: 'The ACL or the policy could not be judged: the page of the bucket says why.' } : notRead(bucket);
  }
}

function reshardCell(bucket: Bucket): Cell {
  if (bucket.reshard === 'queued') return status('Reshard queued', 'info');
  if (bucket.reshard === 'in-progress') return status('Resharding', 'info', 'The gateway is resharding the index of this bucket now.');
  if (bucket.fill_status === 'indexless') return text('Indexless');
  if (bucket.fill_status === 'no local index') return { kind: 'text', text: 'No index here', tip: 'The index of this bucket is in another zone group.' };
  if (bucket.reshard === 'needed') return status('Needs a reshard', 'attention', `The ${bucket.shards} index shards hold more than their limit.`);
  return bucket.stats_read ? text(bucket.shards === 0 ? undefined : `${formatCount(bucket.shards)} shards`) : notRead(bucket);
}

export const BUCKET_COLUMNS: ReadonlyArray<DataTableColumn<Bucket>> = [
  {
    id: 'name', header: 'Name', fit: 'id', required: true, sortKey: (bucket) => bucket.name, text: bucketName,
    cell: (bucket) => (bucket.readable ? <Link to={bucketLink({ tenant: bucket.tenant, bucket: bucket.name })}>{bucket.name}</Link> : cell({ kind: 'text', text: bucket.name, tip: 'The name is not readable by the plugin: it has a character that the plugin does not put in a command.' })),
  },
  { id: 'tenant', header: 'Tenant', fit: 'fixed', width: 112, cell: (bucket) => cell(text(bucket.tenant)), sortKey: (bucket) => bucket.tenant, defaultHidden: true },
  { id: 'owner', header: 'Owner', fit: 'fixed', width: 140, cell: (bucket) => cell(text(bucket.owner)), sortKey: (bucket) => bucket.owner, text: (bucket) => bucket.owner },
  { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => cell(measured(bucket, formatBytes(bucket.bytes))), sortKey: (bucket) => (bucket.size_known ? bucket.bytes : undefined), sortKind: 'number' },
  { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => cell(measured(bucket, formatCount(bucket.objects))), sortKey: (bucket) => (bucket.size_known ? bucket.objects : undefined), sortKind: 'number' },
  { id: 'quota', header: 'Quota', fit: 'fixed', width: 128, cell: (bucket) => cell(quotaCell(bucket)), sortKey: (bucket) => (bucket.stats_read && bucket.quota.enabled && bucket.quota.fill >= 0 ? bucket.quota.fill : undefined), sortKind: 'number' },
  { id: 'public', header: 'Public', fit: 'fixed', width: 132, cell: (bucket) => cell(publicCell(bucket)), sortKey: (bucket) => bucket.public },
  { id: 'versioning', header: 'Versioning', fit: 'fixed', width: 96, cell: (bucket) => cell(text(bucket.versioning)), sortKey: (bucket) => bucket.versioning, defaultHidden: true },
  { id: 'shards', header: 'Index', fit: 'flex', cell: (bucket) => cell(reshardCell(bucket)) },
];

/** There is no gateway: neither a daemon in the service map nor a pool of one. */
export const noGateway = (gateway: Gateway): boolean => gateway.part.state === 'none' || (!gateway.present && gateway.part.state === 'ok');

/** What the list of buckets shows of an answer: the first page says how the part stands, the rows come from every page asked so far. Exported for its test. */
export function BucketsBody({ data, buckets, draft, onDraft, onSearch, searching, more, loadingMore, below, stopped }: {
  readonly data: BucketPage;
  /** Set when the page gave up asking again: reads again. */
  readonly stopped?: (() => void) | undefined;
  readonly buckets: readonly Bucket[];
  readonly draft: string;
  readonly onDraft: (value: string) => void;
  readonly onSearch: () => void;
  readonly searching: string;
  readonly more: (() => void) | undefined;
  readonly loadingMore: boolean;
  readonly below?: ReactNode;
}) {
  const words = told(data.part, BUCKETS);
  const total = Math.max(data.total, buckets.length);
  if (buckets.length === 0 && searching === '' && words !== undefined && words.state !== 'partial') return <ToldView words={words} />;
  if (buckets.length === 0 && searching === '' && noGateway(data.gateway)) return <ToldView words={told({ state: 'none', reason: '', read_at: data.part.read_at }, BUCKETS)!} />;
  const gateway = told(data.gateway.part, { ...BUCKETS, noun: 'The object gateway' });
  return (
    <div className={local.page}>
      {words === undefined ? null : words.state === 'reading' || words.state === 'not-read' ? <Notice tone="info">{words.title}</Notice> : <NoteView words={words} />}
      {gateway === undefined || gateway.state === 'none' || gateway.state === 'reading' || gateway.state === 'not-read' ? null : <NoteView words={{ ...gateway, title: 'Which zone is read is not known' }} />}
      {data.pending > 0 ? <StillReading text={`The stats of ${counted(data.pending, 'bucket', 'buckets')} are still being read.`} stopped={stopped} /> : null}
      {searching !== '' && data.owners_unknown > 0 ? <Notice tone="info">{`The owner of ${counted(data.owners_unknown, 'bucket is', 'buckets are')} not known yet, so a search by owner may not have found ${data.owners_unknown === 1 ? 'it' : 'them'}: their stats are read now.`}</Notice> : null}
      <div className={local.toolbar}>
        <div className={local.search}>
          <SearchField label="Search S3 buckets" placeholder="Search by name, tenant or owner" value={draft} onValueChange={onDraft} onSubmit={onSearch} count={searching === '' ? '' : `${formatCount(total)} found${data.owners_unknown > 0 ? ' so far' : ''}`} />
        </div>
      </div>
      {buckets.length === 0 && searching === '' ? (
        <EmptyState compact icon="package" title={BUCKETS.empty.title} hint={BUCKETS.empty.hint} />
      ) : buckets.length === 0 ? (
        data.owners_unknown > 0 ? (
          <EmptyState compact icon="loader" title="No bucket matches so far" hint={`No bucket or tenant matches "${searching}", and the owner of ${counted(data.owners_unknown, 'bucket is', 'buckets are')} not known yet.`} />
        ) : (
          <EmptyState compact icon="search" title="No bucket matches" hint={`No bucket, tenant or owner matches "${searching}".`} />
        )
      ) : (
        <div className={local.table}>
          <DataTable label="S3 buckets" rows={buckets} getRowKey={(bucket) => bucket.id} columns={BUCKET_COLUMNS} rowsAreImmutable />
        </div>
      )}
      {below}
      <div className={local.footer}>
        <span>{`${total > buckets.length ? `${formatCount(buckets.length)} of ${formatCount(total)}` : formatCount(buckets.length)} ${total === 1 ? 'bucket' : 'buckets'}${data.gateway.zone === '' ? '' : ` in zone ${data.gateway.zone}`}${readWords(data.part.read_at)}`}</span>
        {more === undefined ? null : (
          <Button variant="ghost" size="row" busy={loadingMore} onClick={more}>{`Show more (${formatCount(total - buckets.length)} left)`}</Button>
        )}
      </div>
    </div>
  );
}

function BucketsPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, S3_BUCKET_TYPE);
  const [draft, setDraft] = useState('');
  const [search, setSearch] = useState('');
  useEffect(() => {
    const timer = setTimeout(() => setSearch(draft.trim()), SEARCH_DELAY);
    return () => clearTimeout(timer);
  }, [draft]);
  const params = search === '' ? {} : { search };
  const key = JSON.stringify(params);
  const answer = useBucketPage(connection, params);
  const pages = usePages<BucketPage>(key, answer.data);
  const buckets = rowsOf(connection.connection, 'bucket', pages.lists, (list) => list.buckets);
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The S3 buckets" notFound="This cluster does not serve S3 buckets.">
        {(data) => (
          <BucketsBody
            data={data} buckets={buckets} draft={draft} onDraft={setDraft} onSearch={() => setSearch(draft.trim())} searching={search}
            more={pages.more} loadingMore={pages.loadingMore} stopped={answer.stopped ? answer.retry : undefined}
            below={pages.cursors.map((cursor) => (
              <MorePage<BucketPage> key={`${key}\u0000${cursor}`} connection={connection} action={STORAGE_ACTIONS.buckets} params={params} cursor={cursor} onPage={pages.onPage} what="buckets" />
            ))}
          />
        )}
      </StorageAnswered>
    );
  return (
    <StorageFrame label="S3 buckets content" title={TITLE} subtitle={connection.name} icon="package" trouble={trouble} refresh={{ onSelect: answer.retry, ...(answer.data === undefined ? { disabledReason: 'The buckets are not read yet.' } : {}) }}>
      {body}
    </StorageFrame>
  );
}

/** The buckets of the object gateway, read when the page opens. */
export const bucketsPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'package', layout: 'frame', Body: BucketsPage } satisfies CustomPageV1;

const when = (iso: string): string | undefined => (iso === '' ? undefined : (timeWords(iso) ?? 'Not known'));

const PUBLIC_WORDS: Readonly<Record<Bucket['public'], string>> = {
  acl: 'Yes: an ACL grants access to all users',
  policy: 'Yes: a policy names every principal',
  authenticated: 'Every user of the gateway: an ACL grants all authenticated users access',
  no: 'Not public by the bucket ACL or policy',
  unknown: 'Not known',
};

/** The owner, linked to the page of the user when the owner is a user of the user list (`tenant$id` or `id`). */
function ownerValue(bucket: Bucket): ReactNode {
  if (bucket.owner === '') return undefined;
  const ref = ownerRef(bucket.owner);
  if (ref.kind === 'account') return `Account ${bucket.owner}`;
  return ref.kind === 'user' ? <Link to={s3UserLink(ref)}>{bucket.owner}</Link> : bucket.owner;
}

function indexWords(bucket: Bucket): KeyValueRow[] {
  if (bucket.fill_status === 'indexless') return [{ label: 'Index', value: 'Indexless: the bucket has no index, so it has no shards and cannot be listed' }];
  if (bucket.fill_status === 'no local index') return [{ label: 'Index', value: 'The index of this bucket is in another zone group' }];
  const reshard = { queued: 'Queued', 'in-progress': 'In progress', needed: 'Needed: the shards hold more than their limit', '': bucket.stats_read ? 'Not needed' : 'Not read yet' }[bucket.reshard];
  return [
    { label: 'Shards', value: bucket.stats_read ? formatCount(bucket.shards) : 'Not read yet' },
    { label: 'Shard fill', value: bucket.fill_status === '' ? undefined : bucket.fill_status },
    { label: 'Reshard', value: reshard },
  ];
}

/** What one opened bucket shows, with why it is public or why that is not known. Exported for its test. */
export function BucketBody({ opened }: { readonly opened: OpenedBucket }) {
  const { bucket } = opened;
  const words = told(opened.part, BUCKETS);
  if (bucket === undefined) return words === undefined ? <EmptyState compact icon="package" title="The bucket was not read" /> : <ToldView words={words} />;
  const { quota } = bucket;
  const read = (value: string): string => (!bucket.stats_read ? 'Not read yet' : !bucket.size_known ? `Not known: ${NO_INDEX_SIZE.charAt(0).toLowerCase()}${NO_INDEX_SIZE.slice(1)}` : value);
  const facts: KeyValueRow[] = [
    { label: 'Owner', value: ownerValue(bucket) },
    ...(bucket.tenant === '' ? [] : [{ label: 'Tenant', value: bucket.tenant }]),
    { label: 'Size', value: read(formatBytes(bucket.bytes)) },
    { label: 'Objects', value: read(formatCount(bucket.objects)) },
    { label: 'Created', value: when(bucket.created) },
    { label: 'Placement', value: bucket.placement === '' ? undefined : bucket.placement },
    { label: 'Zone group', value: bucket.zonegroup === '' ? undefined : bucket.zonegroup },
    { label: 'Versioning', value: bucket.versioning === '' ? 'Not read' : bucket.versioning },
    { label: 'Object lock', value: bucket.stats_read ? (bucket.object_lock ? 'On' : 'Off') : 'Not read yet' },
  ];
  const limits: KeyValueRow[] = [
    { label: 'Quota', value: !bucket.stats_read ? 'Not read yet' : quota.enabled ? [quota.max_bytes >= 0 ? formatBytes(quota.max_bytes) : '', quota.max_objects >= 0 ? `${formatCount(quota.max_objects)} objects` : ''].filter((part) => part !== '').join(', ') || 'No limit' : 'No quota' },
    { label: 'Fill', value: quota.enabled && bucket.stats_read && !bucket.size_known ? 'Not known' : quota.enabled && quota.fill >= 0 ? formatPercent(100 * quota.fill) : undefined },
    { label: 'Public', value: PUBLIC_WORDS[bucket.public] },
    { label: 'Why', value: opened.public_why === '' ? undefined : opened.public_why },
  ];
  return (
    <div className={local.detail}>
      {bucket.public === 'acl' || bucket.public === 'policy' ? <Notice tone="warning" title="This bucket is public">{opened.public_why}</Notice> : null}
      <SectionCard title="Bucket" pad>
        <KeyValue labelWidth={130} rows={facts} />
      </SectionCard>
      <SectionCard title="Index" pad>
        <KeyValue labelWidth={130} rows={indexWords(bucket)} />
      </SectionCard>
      <SectionCard title="Quota and access" pad>
        <KeyValue labelWidth={130} rows={limits} />
        <p className={local.muted}>Public is judged from the bucket ACL and the bucket policy. The ACLs of single objects are not read: an object can be public in a bucket that is not.</p>
      </SectionCard>
    </div>
  );
}

function BucketPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, S3_BUCKET_TYPE);
  const { tenant = '', bucket: name } = route.params;
  const answer = useBucket(connection, name === undefined ? undefined : { tenant, bucket: name });
  const body =
    name === undefined ? (
      <EmptyState compact icon="package" title="No bucket is named" hint="Open a bucket from the list of S3 buckets." action={{ label: 'S3 buckets', onSelect: () => openPage?.({ page: S3_BUCKETS_PAGE }) }} />
    ) : connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The bucket" notFound="This bucket does not exist any more. It may have been removed.">
        {(data) => <BucketBody opened={data} />}
      </StorageAnswered>
    );
  return (
    <StorageFrame
      label="S3 bucket content" title={name ?? TITLE} subtitle={connection.name} icon="package" trouble={trouble}
      facts={tenant === '' ? [] : [{ text: `tenant ${tenant}` }]}
      refresh={{ onSelect: answer.retry, ...(answer.data === undefined ? { disabledReason: 'The bucket is not read yet.' } : {}) }}
    >
      {body}
    </StorageFrame>
  );
}

/** One bucket: its owner, use, quota, index shards and whether it is public. */
export const bucketDetailPage = { kind: 'custom', scope: 'connection', title: 'S3 bucket', icon: 'package', layout: 'frame', Body: BucketPage } satisfies CustomPageV1;
