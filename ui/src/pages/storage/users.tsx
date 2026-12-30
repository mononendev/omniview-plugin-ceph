import { CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, type Cell, type DataTableColumn } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useDeferredValue, useMemo, useState, type ReactNode } from 'react';

import { counted, formatBytes, formatCount, timeWords } from '../../ceph';
import { useBucketPage, useS3Users, type Bucket, type S3User, type UserList } from '../../data/useStorage';
import { useCluster } from '../../data/useCluster';
import { useListed } from '../../data/useListed';
import { text } from '../../kinds/cells';
import { S3_USER_TYPE, bucketLink, s3UserLink, S3_USERS_PAGE } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { NoteView, readWords, StorageAnswered, StorageFrame, ToldView, StillReading } from './parts';
import { userKey } from './owner';
import local from './storage.module.css';
import { measured, noGateway } from './buckets';
import { blocks, S3_USERS, told } from './words';

const TITLE = 'S3 users';

const cell = (view: Cell): ReactNode => <CellView cell={view} />;
const NOT_READ: Cell = { kind: 'text', text: 'Not read yet', tip: 'The stats of the users are read in rounds. This page asks again.' };


/** How many buckets a user owns; "Not known" when `bucket limit check` could not be read, never -1. */
const bucketCount = (user: S3User): Cell =>
  user.buckets < 0
    ? { kind: 'text', text: 'Not known', tip: 'bucket limit check, which counts the buckets of each user, could not be read, or did not name this user.' }
    : { kind: 'text', text: `At least ${formatCount(user.buckets)}`, tip: 'As bucket limit check counts them: without buckets that have no index. The page of the user adds those whose stats name it.' };

export const USER_COLUMNS: ReadonlyArray<DataTableColumn<S3User>> = [
  { id: 'id', header: 'User', fit: 'id', required: true, sortKey: (user) => user.id, text: userKey, cell: (user) => <Link to={s3UserLink(user)}>{user.id}</Link> },
  { id: 'tenant', header: 'Tenant', fit: 'fixed', width: 120, cell: (user) => cell(text(user.tenant)), sortKey: (user) => user.tenant },
  { id: 'buckets', header: 'Buckets', fit: 'fixed', width: 88, align: 'end', cell: (user) => cell(bucketCount(user)), sortKey: (user) => (user.buckets < 0 ? undefined : user.buckets), sortKind: 'number' },
  { id: 'bytes', header: 'Used', fit: 'fixed', width: 96, align: 'end', cell: (user) => cell(user.stats_read ? text(formatBytes(user.bytes)) : NOT_READ), sortKey: (user) => (user.stats_read ? user.bytes : undefined), sortKind: 'number' },
  { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (user) => cell(user.stats_read ? text(formatCount(user.objects)) : NOT_READ), sortKey: (user) => (user.stats_read ? user.objects : undefined), sortKind: 'number' },
  { id: 'sync', header: 'Last stats sync', fit: 'flex', cell: (user) => cell(user.stats_read ? text(timeWords(user.last_sync), 'The gateway has not summed the stats of this user yet') : NOT_READ) },
];

/** What the list of S3 users shows of an answer. Exported for its test. */
export function UsersBody({ data, query, onQuery, stopped }: { readonly data: UserList; readonly query: string; readonly onQuery: (value: string) => void; readonly stopped?: (() => void) | undefined }) {
  const lower = useDeferredValue(query.trim().toLowerCase());
  const rows = useMemo(() => (lower === '' ? data.users : data.users.filter((user) => userKey(user).toLowerCase().includes(lower))), [data.users, lower]);
  const words = told(data.part, S3_USERS);
  if (data.users.length === 0 && words !== undefined && words.state !== 'partial') return <ToldView words={words} />;
  return (
    <div className={local.page}>
      {words === undefined ? null : words.state === 'reading' || words.state === 'not-read' ? <Notice tone="info">{words.title}</Notice> : <NoteView words={words} />}
      {data.pending > 0 ? <StillReading text={`The use of ${formatCount(data.pending)} ${data.pending === 1 ? 'user' : 'users'} is still being read.`} stopped={stopped} /> : null}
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
        <span>{`${formatCount(data.users.length)} ${data.users.length === 1 ? 'user' : 'users'}. Their names, keys and quotas are not read: the plugin never runs the command that prints keys${readWords(data.part.read_at)}.`}</span>
      </div>
    </div>
  );
}

function UsersPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, S3_USER_TYPE);
  const [query, setQuery] = useState('');
  const answer = useS3Users(connection);
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The S3 users" notFound="This cluster does not serve S3 users.">
        {(data) => <UsersBody data={data} query={query} onQuery={setQuery} stopped={answer.stopped ? answer.retry : undefined} />}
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

/** The buckets that a user owns, by the owner the gateway writes (`owner.ts`): for a user whose buckets `bucket limit check` did not name. */
export const ownedBy = (user: S3User, buckets: readonly Bucket[]): readonly Bucket[] => buckets.filter((bucket) => bucket.owner === userKey(user));

/** A bucket that `bucket limit check` names but whose stats are not read: its name, and "not read yet" for the rest. */
const namedOnly = (id: string): Bucket => {
  const slash = id.indexOf('/');
  const [tenant, name] = slash < 0 ? ['', id] : [id.slice(0, slash), id.slice(slash + 1)];
  return {
    id, name, tenant, owner: '', readable: true, stats_read: false, size_known: false, bytes: 0, objects: 0, quota: { enabled: false, max_bytes: -1, max_objects: -1, fill: -1 }, created: '', placement: '', zonegroup: '',
    shards: 0, fill_status: '', reshard: '', versioning: '', object_lock: false, public: 'unknown',
  };
};

/** What the page knows of the buckets: a list (a search by the user's name), why it could not be read, whether it holds more, and how many buckets have no known owner yet. */
export type UserBuckets = {
  readonly list: readonly Bucket[];
  readonly why: string | undefined;
  readonly more?: boolean;
  readonly ownersUnknown?: number;
  readonly stopped?: (() => void) | undefined;
  /** Why the bucket list is not complete (cut after its first names, or names not readable); undefined when it is. */
  readonly cut?: string | undefined;
};


/**
 * What one user shows, with the buckets it owns. `bucket limit check` names them when it could be read (the users right); otherwise the buckets whose known owner is the user are shown, and the count of buckets whose
 * owner is not known yet is said: "owns no bucket" only when every owner is known. Exported for its test.
 */
/**
 * One user. Its buckets are those that bucket limit check names (it leaves out a bucket without an index) and those of
 * the bucket list whose stats name the user: both, for neither is complete alone. Owners that are not known yet stay
 * said, and "owns no bucket" is said only when both are read and empty and no owner is unknown.
 */
export function UserBody({ user, buckets }: { readonly user: S3User; readonly buckets: UserBuckets | undefined }) {
  const listRead = buckets !== undefined && buckets.why === undefined;
  const list = listRead ? buckets.list : [];
  const byId = new Map(list.map((bucket) => [bucket.id, bucket] as const));
  const ids = [...new Set([...user.bucket_ids, ...ownedBy(user, list).map((bucket) => bucket.id)])];
  const owned = ids.map((id) => byId.get(id) ?? namedOnly(id));
  const unknown = listRead ? (buckets.ownersUnknown ?? 0) : 0;
  // The count is known only when the bucket list was read whole and every owner in it is known.
  const complete = listRead && unknown === 0 && buckets.more !== true && buckets.cut === undefined;
  // The gateway counts no object of a bucket without an index: the use of the user leaves those out.
  const noIndex = owned.filter((bucket) => bucket.stats_read && !bucket.size_known).length;
  const uncounted = noIndex === 0 ? '' : `, without ${counted(noIndex, 'bucket', 'buckets')} without an index, whose size the gateway does not count`;
  const count = complete ? formatCount(owned.length) : owned.length === 0 ? 'Not known' : `At least ${formatCount(owned.length)}`;
  return (
    <div className={local.detail}>
      <SectionCard title="User" pad>
        <KeyValue
          labelWidth={130}
          rows={[
            { label: 'User', value: user.id },
            ...(user.tenant === '' ? [] : [{ label: 'Tenant', value: user.tenant }]),
            { label: 'Buckets', value: count },
            { label: 'Used', value: user.stats_read ? `${formatBytes(user.bytes)}${uncounted}` : 'Not read yet' },
            { label: 'Objects', value: user.stats_read ? `${formatCount(user.objects)}${uncounted}` : 'Not read yet' },
            { label: 'Last stats sync', value: user.stats_read ? (timeWords(user.last_sync) ?? 'Not synced yet') : 'Not read yet' },
          ]}
        />
      </SectionCard>
      <SectionCard title="Buckets" count={complete ? owned.length : undefined} pad={owned.length === 0}>
        {owned.length > 0 ? (
          <DataTable
            label={`Buckets of ${userKey(user)}`} rows={owned} getRowKey={(bucket) => bucket.id} rowsAreImmutable
            columns={[
              { id: 'name', header: 'Name', fit: 'id', required: true, sortKey: (bucket) => bucket.name, text: (bucket) => bucket.name, cell: (bucket) => (bucket.readable ? <Link to={bucketLink({ tenant: bucket.tenant, bucket: bucket.name })}>{bucket.name}</Link> : bucket.name) },
              { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => <CellView cell={measured(bucket, formatBytes(bucket.bytes))} />, sortKey: (bucket) => (bucket.size_known ? bucket.bytes : undefined), sortKind: 'number' },
              { id: 'objects', header: 'Objects', fit: 'fixed', width: 96, align: 'end', cell: (bucket) => <CellView cell={measured(bucket, formatCount(bucket.objects))} />, sortKey: (bucket) => (bucket.size_known ? bucket.objects : undefined), sortKind: 'number' },
            ]}
          />
        ) : complete ? (
          <p className={local.muted}>This user owns no bucket.</p>
        ) : buckets === undefined ? (
          <p className={local.muted}>The bucket list is not read yet.</p>
        ) : null}
        {buckets?.why !== undefined ? <p className={local.muted}>{`The bucket list could not be read: ${buckets.why}${user.bucket_ids.length > 0 ? ' The buckets shown are those bucket limit check names, which leaves out buckets without an index.' : ''}`}</p> : null}
        {unknown > 0 ? <StillReading text={`The owner of ${counted(unknown, 'bucket is', 'buckets are')} not known yet: their stats are read now.`} stopped={buckets?.stopped} /> : null}
        {listRead && buckets.cut !== undefined ? <p className={local.muted}>{`The bucket list is not complete, so this user may own more: ${buckets.cut}`}</p> : null}
        {listRead && buckets.more === true ? <p className={local.muted}>More buckets match this user than one answer holds: the S3 buckets page lists them all.</p> : null}
      </SectionCard>
    </div>
  );
}

function UserPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, S3_USER_TYPE);
  const { tenant = '', user: id } = route.params;
  const answer = useS3Users(connection, id !== undefined);
  // The buckets whose name, tenant or owner holds the user, as the gateway writes it; only the owner that is the user stays.
  // Not while the users part is blocked: the page says why, and the stats of every bucket would be read for nothing.
  const usersBlocked = answer.data === undefined || blocks(answer.data.part);
  const search = useMemo(() => (id === undefined || usersBlocked ? undefined : { search: userKey({ tenant, id }) }), [id, tenant, usersBlocked]);
  const buckets = useBucketPage(connection, search);
  const found = answer.data?.users.find((candidate) => candidate.id === id && candidate.tenant === tenant);
  const bucketList =
    buckets.data === undefined
      ? undefined
      : { list: buckets.data.buckets, more: buckets.data.next_cursor !== '', ownersUnknown: buckets.data.owners_unknown, stopped: buckets.stopped ? buckets.retry : undefined, cut: buckets.data.part.state === 'partial' ? buckets.data.part.reason : undefined, why: blocks(buckets.data.part) ? told(buckets.data.part, { ...S3_USERS, noun: 'S3 buckets' })?.hint : noGateway(buckets.data.gateway) ? 'There is no object gateway.' : undefined };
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
