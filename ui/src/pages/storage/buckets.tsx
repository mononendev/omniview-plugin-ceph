import { CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, type Cell, type DataTableColumn, type KeyValueRow } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useDeferredValue, useMemo, useState, type ReactNode } from 'react';

import { formatBytes, formatCount, formatPercent, timeWords } from '../../ceph';
import { useBucket, useBuckets, type Bucket, type BucketList, type Gateway } from '../../data/useStorage';
import { useCluster } from '../../data/useCluster';
import { status, text } from '../../kinds/cells';
import { bucketLink, s3UserLink, S3_BUCKETS_PAGE } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { Answered } from '../../parts/Shared';
import { NoteView, StorageFrame, ToldView } from './parts';
import local from './storage.module.css';
import { BUCKETS, told } from './words';

const TITLE = 'S3 buckets';

const cell = (view: Cell): ReactNode => <CellView cell={view} />;
const NOT_READ: Cell = { kind: 'text', text: 'Not read yet', tip: 'The stats of the buckets are read in rounds. This page asks again.' };

/** The name of a bucket with its tenant, as the gateway names it. */
export const bucketName = (bucket: Pick<Bucket, 'tenant' | 'name'>): string => (bucket.tenant === '' ? bucket.name : `${bucket.tenant}/${bucket.name}`);

/** How full the quota is, or that there is none. */
function quotaCell(bucket: Bucket): Cell {
  if (!bucket.stats_read) return NOT_READ;
  const { quota } = bucket;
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
    case 'no':
      return text('No');
    default:
      return { kind: 'text', text: 'Not read', tip: 'Whether the bucket is public was not read.' };
  }
}

function reshardCell(bucket: Bucket): Cell {
  if (bucket.reshard === 'queued') return status('Reshard queued', 'info');
  if (bucket.reshard === 'needed') return status('Needs a reshard', 'attention', `The ${bucket.shards} index shards hold more than their limit.`);
  return bucket.stats_read ? text(bucket.shards === 0 ? undefined : `${formatCount(bucket.shards)} shards`) : NOT_READ;
}

export const BUCKET_COLUMNS: ReadonlyArray<DataTableColumn<Bucket>> = [
  {
    id: 'name', header: 'Name', fit: 'id', required: true, sortKey: (bucket) => bucket.name, text: bucketName,
    cell: (bucket) => (bucket.readable ? <Link to={bucketLink({ tenant: bucket.tenant, bucket: bucket.name })}>{bucket.name}</Link> : cell({ kind: 'text', text: bucket.name, tip: 'The name is not readable by the plugin: it has a character that the plugin does not put in a command.' })),
  },
  { id: 'tenant', header: 'Tenant', fit: 'fixed', width: 112, cell: (bucket) => cell(text(bucket.tenant)), sortKey: (bucket) => bucket.tenant, defaultHidden: true },
  { id: 'owner', header: 'Owner', fit: 'fixed', width: 140, cell: (bucket) => cell(text(bucket.owner)), sortKey: (bucket) => bucket.owner, text: (bucket) => bucket.owner },
  { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => cell(bucket.stats_read ? text(formatBytes(bucket.bytes)) : NOT_READ), sortKey: (bucket) => (bucket.stats_read ? bucket.bytes : undefined), sortKind: 'number' },
  { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => cell(bucket.stats_read ? text(formatCount(bucket.objects)) : NOT_READ), sortKey: (bucket) => (bucket.stats_read ? bucket.objects : undefined), sortKind: 'number' },
  { id: 'quota', header: 'Quota', fit: 'fixed', width: 128, cell: (bucket) => cell(quotaCell(bucket)), sortKey: (bucket) => (bucket.stats_read && bucket.quota.enabled && bucket.quota.fill >= 0 ? bucket.quota.fill : undefined), sortKind: 'number' },
  { id: 'public', header: 'Public', fit: 'fixed', width: 132, cell: (bucket) => cell(publicCell(bucket)), sortKey: (bucket) => bucket.public },
  { id: 'versioning', header: 'Versioning', fit: 'fixed', width: 96, cell: (bucket) => cell(text(bucket.versioning)), sortKey: (bucket) => bucket.versioning, defaultHidden: true },
  { id: 'shards', header: 'Index', fit: 'flex', cell: (bucket) => cell(reshardCell(bucket)) },
];

const matches = (bucket: Bucket, query: string): boolean => `${bucketName(bucket)} ${bucket.owner}`.toLowerCase().includes(query);

/** There is no gateway: neither a daemon in the service map nor a pool of one. */
export const noGateway = (gateway: Gateway): boolean => gateway.part.state === 'none' || (!gateway.present && gateway.part.state === 'ok');

/** What the list of buckets shows of an answer. Exported for its test. */
export function BucketsBody({ data, query, onQuery }: { readonly data: BucketList; readonly query: string; readonly onQuery: (value: string) => void }) {
  const lower = useDeferredValue(query.trim().toLowerCase());
  const rows = useMemo(() => (lower === '' ? data.buckets : data.buckets.filter((bucket) => matches(bucket, lower))), [data.buckets, lower]);
  const words = told(data.part, BUCKETS);
  if (data.buckets.length === 0 && words !== undefined && words.state !== 'partial') return <ToldView words={words} />;
  if (data.buckets.length === 0 && noGateway(data.gateway)) return <ToldView words={told({ state: 'none', reason: '', read_at: data.part.read_at }, BUCKETS)!} />;
  const gateway = told(data.gateway.part, { ...BUCKETS, noun: 'The object gateway' });
  return (
    <div className={local.page}>
      {words === undefined ? null : words.state === 'reading' || words.state === 'not-read' ? <Notice tone="info">{words.title}</Notice> : <NoteView words={words} />}
      {gateway === undefined || gateway.state === 'none' || gateway.state === 'reading' || gateway.state === 'not-read' ? null : <NoteView words={{ ...gateway, title: 'Which zone is read is not known' }} />}
      <div className={local.toolbar}>
        <div className={local.search}>
          <SearchField label="Search S3 buckets" placeholder="Search by name or owner" value={query} onValueChange={onQuery} count={lower === '' ? '' : `${formatCount(rows.length)} of ${formatCount(data.buckets.length)}`} />
        </div>
      </div>
      {data.buckets.length === 0 ? (
        <EmptyState compact icon="package" title={BUCKETS.empty.title} hint={BUCKETS.empty.hint} />
      ) : rows.length === 0 ? (
        <EmptyState compact icon="search" title="No bucket matches" hint={`No bucket or owner matches "${query.trim()}".`} />
      ) : (
        <div className={local.table}>
          <DataTable label="S3 buckets" rows={rows} getRowKey={(bucket) => bucket.id} columns={BUCKET_COLUMNS} rowsAreImmutable />
        </div>
      )}
      <div className={local.footer}>
        <span>{`${formatCount(data.buckets.length)} ${data.buckets.length === 1 ? 'bucket' : 'buckets'}${data.gateway.zone === '' ? '' : ` in zone ${data.gateway.zone}`}`}</span>
      </div>
    </div>
  );
}

function BucketsPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const [query, setQuery] = useState('');
  const answer = useBuckets(connection);
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <Answered answer={answer} cluster={cluster} what="The S3 buckets" notFound="This cluster does not serve S3 buckets.">
        {(data) => <BucketsBody data={data} query={query} onQuery={setQuery} />}
      </Answered>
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

/** What one bucket shows. Exported for its test. */
export function BucketBody({ bucket }: { readonly bucket: Bucket }) {
  const { quota } = bucket;
  const read = (value: string): string => (bucket.stats_read ? value : 'Not read yet');
  const facts: KeyValueRow[] = [
    { label: 'Owner', value: bucket.owner === '' ? undefined : <Link to={s3UserLink({ tenant: bucket.tenant, id: bucket.owner.includes('$') ? bucket.owner.slice(bucket.owner.indexOf('$') + 1) : bucket.owner })}>{bucket.owner}</Link> },
    ...(bucket.tenant === '' ? [] : [{ label: 'Tenant', value: bucket.tenant }]),
    { label: 'Size', value: read(formatBytes(bucket.bytes)) },
    { label: 'Objects', value: read(formatCount(bucket.objects)) },
    { label: 'Created', value: when(bucket.created) },
    { label: 'Placement', value: bucket.placement === '' ? undefined : bucket.placement },
    { label: 'Zone group', value: bucket.zonegroup === '' ? undefined : bucket.zonegroup },
    { label: 'Versioning', value: bucket.versioning === '' ? 'Not read' : bucket.versioning },
    { label: 'Object lock', value: bucket.stats_read ? (bucket.object_lock ? 'On' : 'Off') : 'Not read yet' },
  ];
  const index: KeyValueRow[] = [
    { label: 'Shards', value: read(formatCount(bucket.shards)) },
    { label: 'Shard fill', value: bucket.fill_status === '' ? undefined : bucket.fill_status },
    { label: 'Reshard', value: bucket.reshard === 'queued' ? 'Queued' : bucket.reshard === 'needed' ? 'Needed: the shards hold more than their limit' : bucket.stats_read ? 'Not needed' : 'Not read yet' },
  ];
  const limits: KeyValueRow[] = [
    { label: 'Quota', value: !bucket.stats_read ? 'Not read yet' : quota.enabled ? [quota.max_bytes >= 0 ? formatBytes(quota.max_bytes) : '', quota.max_objects >= 0 ? `${formatCount(quota.max_objects)} objects` : ''].filter((part) => part !== '').join(', ') || 'No limit' : 'No quota' },
    { label: 'Fill', value: quota.enabled && quota.fill >= 0 ? formatPercent(100 * quota.fill) : undefined },
    { label: 'Public', value: bucket.public === 'acl' ? 'Yes: an ACL grants access to all users' : bucket.public === 'policy' ? 'Yes: a policy names every principal' : bucket.public === 'no' ? 'No' : 'Not read' },
  ];
  return (
    <div className={local.detail}>
      {bucket.stats_read ? null : <Notice tone="info">The stats of this bucket are still being read. This page updates by itself.</Notice>}
      {bucket.public === 'acl' || bucket.public === 'policy' ? <Notice tone="warning" title="This bucket is public">{bucket.public === 'acl' ? 'An ACL grants access to all users.' : 'A bucket policy names every principal.'}</Notice> : null}
      <SectionCard title="Bucket" pad>
        <KeyValue labelWidth={130} rows={facts} />
      </SectionCard>
      <SectionCard title="Index" pad>
        <KeyValue labelWidth={130} rows={index} />
      </SectionCard>
      <SectionCard title="Quota and access" pad>
        <KeyValue labelWidth={130} rows={limits} />
      </SectionCard>
    </div>
  );
}

function BucketPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const { tenant = '', bucket: name } = route.params;
  const answer = useBucket(connection, name === undefined ? undefined : { tenant, bucket: name });
  const body =
    name === undefined ? (
      <EmptyState compact icon="package" title="No bucket is named" hint="Open a bucket from the list of S3 buckets." action={{ label: 'S3 buckets', onSelect: () => openPage?.({ page: S3_BUCKETS_PAGE }) }} />
    ) : connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <Answered answer={answer} cluster={cluster} what="The bucket" notFound="This bucket does not exist any more. It may have been removed.">
        {(data) => <BucketBody bucket={data} />}
      </Answered>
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
