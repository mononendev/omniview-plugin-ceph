import { CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, type Cell, type DataTableColumn } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useDeferredValue, useMemo, useState, type ReactNode } from 'react';

import { formatBytes, formatCount, timeWords } from '../../ceph';
import { useBucketPage, useS3Users, type Bucket, type S3User, type UserList } from '../../data/useStorage';
import { useCluster } from '../../data/useCluster';
import { text } from '../../kinds/cells';
import { bucketLink, s3UserLink, S3_USERS_PAGE } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { NoteView, StorageAnswered, StorageFrame, ToldView } from './parts';
import { userKey } from './owner';
import local from './storage.module.css';
import { noGateway } from './buckets';
import { blocks, S3_USERS, told } from './words';

const TITLE = 'S3 users';

const cell = (view: Cell): ReactNode => <CellView cell={view} />;
const NOT_READ: Cell = { kind: 'text', text: 'Not read yet', tip: 'The stats of the users are read in rounds. This page asks again.' };


export const USER_COLUMNS: ReadonlyArray<DataTableColumn<S3User>> = [
  { id: 'id', header: 'User', fit: 'id', required: true, sortKey: (user) => user.id, text: userKey, cell: (user) => <Link to={s3UserLink(user)}>{user.id}</Link> },
  { id: 'tenant', header: 'Tenant', fit: 'fixed', width: 120, cell: (user) => cell(text(user.tenant)), sortKey: (user) => user.tenant },
  { id: 'buckets', header: 'Buckets', fit: 'fixed', width: 88, align: 'end', cell: (user) => formatCount(user.buckets), sortKey: (user) => user.buckets, sortKind: 'number' },
  { id: 'bytes', header: 'Used', fit: 'fixed', width: 96, align: 'end', cell: (user) => cell(user.stats_read ? text(formatBytes(user.bytes)) : NOT_READ), sortKey: (user) => (user.stats_read ? user.bytes : undefined), sortKind: 'number' },
  { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (user) => cell(user.stats_read ? text(formatCount(user.objects)) : NOT_READ), sortKey: (user) => (user.stats_read ? user.objects : undefined), sortKind: 'number' },
  { id: 'sync', header: 'Last stats sync', fit: 'flex', cell: (user) => cell(user.stats_read ? text(timeWords(user.last_sync), 'The gateway has not summed the stats of this user yet') : NOT_READ) },
];

/** What the list of S3 users shows of an answer. Exported for its test. */
export function UsersBody({ data, query, onQuery }: { readonly data: UserList; readonly query: string; readonly onQuery: (value: string) => void }) {
  const lower = useDeferredValue(query.trim().toLowerCase());
  const rows = useMemo(() => (lower === '' ? data.users : data.users.filter((user) => userKey(user).toLowerCase().includes(lower))), [data.users, lower]);
  const words = told(data.part, S3_USERS);
  if (data.users.length === 0 && words !== undefined && words.state !== 'partial') return <ToldView words={words} />;
  return (
    <div className={local.page}>
      {words === undefined ? null : words.state === 'reading' || words.state === 'not-read' ? <Notice tone="info">{words.title}</Notice> : <NoteView words={words} />}
      {data.pending > 0 ? <Notice tone="info">{`The use of ${formatCount(data.pending)} ${data.pending === 1 ? 'user' : 'users'} is still being read. This page asks again by itself.`}</Notice> : null}
      <div className={local.toolbar}>
        <div className={local.search}>
          <SearchField label="Search S3 users" placeholder="Search by user or tenant" value={query} onValueChange={onQuery} count={lower === '' ? '' : `${formatCount(rows.length)} of ${formatCount(data.users.length)}`} />
        </div>
      </div>
      {data.users.length === 0 ? (
        <EmptyState compact icon="users" title={S3_USERS.empty.title} hint={S3_USERS.empty.hint} />
      ) : rows.length === 0 ? (
        <EmptyState compact icon="search" title="No user matches" hint={`No user matches "${query.trim()}".`} />
      ) : (
        <div className={local.table}>
          <DataTable label="S3 users" rows={rows} getRowKey={userKey} columns={USER_COLUMNS} rowsAreImmutable />
        </div>
      )}
      <div className={local.footer}>
        <span>{`${formatCount(data.users.length)} ${data.users.length === 1 ? 'user' : 'users'}. Their names, keys and quotas are not read: the plugin never runs the command that prints keys.`}</span>
      </div>
    </div>
  );
}

function UsersPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  const [query, setQuery] = useState('');
  const answer = useS3Users(connection);
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The S3 users" notFound="This cluster does not serve S3 users.">
        {(data) => <UsersBody data={data} query={query} onQuery={setQuery} />}
      </StorageAnswered>
    );
  return (
    <StorageFrame label="S3 users content" title={TITLE} subtitle={connection.name} icon="users" trouble={trouble} refresh={{ onSelect: answer.retry, ...(answer.data === undefined ? { disabledReason: 'The users are not read yet.' } : {}) }}>
      {body}
    </StorageFrame>
  );
}

/** The users of the object gateway, read when the page opens. */
export const usersPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'users', layout: 'frame', Body: UsersPage } satisfies CustomPageV1;

/** The buckets that a user owns: the gateway writes the owner of a bucket as it writes the user (`owner.ts`). */
export const ownedBy = (user: S3User, buckets: readonly Bucket[]): readonly Bucket[] => buckets.filter((bucket) => bucket.owner === userKey(user));

/** What one user shows, with the buckets it owns when the buckets could be read. `more` says that the search found more buckets than one answer holds. Exported for its test. */
export function UserBody({ user, buckets }: { readonly user: S3User; readonly buckets: { readonly list: readonly Bucket[]; readonly why: string | undefined; readonly more?: boolean } | undefined }) {
  const owned = buckets === undefined ? [] : ownedBy(user, buckets.list);
  return (
    <div className={local.detail}>
      <SectionCard title="User" pad>
        <KeyValue
          labelWidth={130}
          rows={[
            { label: 'User', value: user.id },
            ...(user.tenant === '' ? [] : [{ label: 'Tenant', value: user.tenant }]),
            { label: 'Buckets', value: formatCount(user.buckets) },
            { label: 'Used', value: user.stats_read ? formatBytes(user.bytes) : 'Not read yet' },
            { label: 'Objects', value: user.stats_read ? formatCount(user.objects) : 'Not read yet' },
            { label: 'Last stats sync', value: user.stats_read ? (timeWords(user.last_sync) ?? 'Not synced yet') : 'Not read yet' },
          ]}
        />
      </SectionCard>
      <SectionCard title="Buckets" count={buckets === undefined || buckets.why !== undefined ? undefined : owned.length} pad={owned.length === 0}>
        {buckets === undefined ? (
          <p className={local.muted}>Not read yet.</p>
        ) : buckets.why !== undefined ? (
          <p className={local.muted}>{`The buckets could not be listed: ${buckets.why}`}</p>
        ) : owned.length === 0 ? (
          <p className={local.muted}>This user owns no bucket.</p>
        ) : (
          <DataTable
            label={`Buckets of ${userKey(user)}`} rows={owned} getRowKey={(bucket) => bucket.id} rowsAreImmutable
            columns={[
              { id: 'name', header: 'Name', fit: 'id', required: true, sortKey: (bucket) => bucket.name, text: (bucket) => bucket.name, cell: (bucket) => (bucket.readable ? <Link to={bucketLink({ tenant: bucket.tenant, bucket: bucket.name })}>{bucket.name}</Link> : bucket.name) },
              { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => (bucket.stats_read ? formatBytes(bucket.bytes) : 'Not read yet'), sortKey: (bucket) => (bucket.stats_read ? bucket.bytes : undefined), sortKind: 'number' },
              { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => (bucket.stats_read ? formatCount(bucket.objects) : 'Not read yet'), sortKey: (bucket) => (bucket.stats_read ? bucket.objects : undefined), sortKind: 'number' },
            ]}
          />
        )}
        {buckets?.more === true ? <p className={local.muted}>More buckets match this user than one answer holds: the S3 buckets page lists them all.</p> : null}
      </SectionCard>
    </div>
  );
}

function UserPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  const { tenant = '', user: id } = route.params;
  const answer = useS3Users(connection, id !== undefined);
  // The buckets whose name, tenant or owner holds the user, as the gateway writes it; only the owner that is the user stays.
  const buckets = useBucketPage(connection, id === undefined ? undefined : { search: userKey({ tenant, id }) });
  const found = answer.data?.users.find((candidate) => candidate.id === id && candidate.tenant === tenant);
  const bucketList =
    buckets.data === undefined
      ? undefined
      : { list: buckets.data.buckets, more: buckets.data.next_cursor !== '', why: blocks(buckets.data.part) ? told(buckets.data.part, { ...S3_USERS, noun: 'S3 buckets' })?.hint : noGateway(buckets.data.gateway) ? 'There is no object gateway.' : undefined };
  const body =
    id === undefined ? (
      <EmptyState compact icon="users" title="No user is named" hint="Open a user from the list of S3 users." action={{ label: 'S3 users', onSelect: () => openPage?.({ page: S3_USERS_PAGE }) }} />
    ) : connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The user" notFound="This user does not exist any more.">
        {(data) => {
          const user = data.users.find((candidate) => candidate.id === id && candidate.tenant === tenant);
          const words = told(data.part, S3_USERS);
          if (user !== undefined) return <UserBody user={user} buckets={bucketList} />;
          return words !== undefined && words.state !== 'partial' ? <ToldView words={words} /> : <EmptyState compact icon="users" title="This user is not in the list" hint={words?.state === 'partial' ? words.hint : 'It may have been removed.'} />;
        }}
      </StorageAnswered>
    );
  return (
    <StorageFrame
      label="S3 user content" title={id ?? TITLE} subtitle={connection.name} icon="users" trouble={trouble}
      facts={tenant === '' ? [] : [{ text: `tenant ${tenant}` }]}
      refresh={{ onSelect: answer.retry, ...(found === undefined ? { disabledReason: 'The user is not read yet.' } : {}) }}
    >
      {body}
    </StorageFrame>
  );
}

/** One user: its use and the buckets it owns. */
export const userDetailPage = { kind: 'custom', scope: 'connection', title: 'S3 user', icon: 'users', layout: 'frame', Body: UserPage } satisfies CustomPageV1;
