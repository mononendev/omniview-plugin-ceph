import { Button, CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, Status, type Cell, type DataTableColumn, type KeyValueRow } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useEffect, useState, type ReactNode } from 'react';

import { counted, formatBytes, formatCount, timeWords } from '../../ceph';
import type { CephConnection } from '../../data/connection';
import { useCluster } from '../../data/useCluster';
import { useImage, useImagePage, type Image, type ImageLink, type ImageList, type PoolImages } from '../../data/useStorage';
import { IMAGES_PAGE, imageLink, poolImagesLink } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { Answered, answerWords } from '../../parts/Shared';
import { text } from '../../kinds/cells';
import local from './storage.module.css';
import { NoteView, StorageFrame, ToldView } from './parts';
import { IMAGES, leftOut, measureText, measureWhy, told } from './words';

const TITLE = 'Block images';
const SEARCH_DELAY = 500;

/** What the name of an image says it is, when it says. */
const LOOKS: Readonly<Record<string, string>> = {
  'proxmox-vm-disk': 'Proxmox VE disk',
  'proxmox-template-disk': 'Proxmox VE template disk',
  'kubernetes-csi': 'Kubernetes volume',
};

const looksText = (image: Pick<Image, 'looks_like' | 'guest'>): string => {
  const word = LOOKS[image.looks_like];
  return word === undefined ? '' : image.guest > 0 ? `${word} of guest ${image.guest}` : word;
};

const nameOf = (image: Pick<Image, 'pool' | 'namespace' | 'name'>): string => [image.pool, image.namespace, image.name].filter((part) => part !== '').join('/');

/** A number whose header the reader has not come to yet: said so, and not as zero. */
const unread = (image: Image): Cell | undefined => (image.header_read ? undefined : { kind: 'text', text: 'Not read yet', tip: 'The headers are read in rounds, for the images that are listed. This page asks again.' });

function usedCell(image: Image): Cell {
  const waiting = unread(image);
  if (waiting !== undefined) return waiting;
  const why = measureWhy(image.used);
  return why === undefined ? { kind: 'text', text: measureText(image.used) } : { kind: 'text', text: measureText(image.used), tip: why };
}

const cell = (view: Cell): ReactNode => <CellView cell={view} />;

/** The columns of the list. A name that the plugin does not put in a command has no page. */
export const IMAGE_COLUMNS: ReadonlyArray<DataTableColumn<Image>> = [
  {
    id: 'name', header: 'Name', fit: 'id', required: true, sortKey: (image) => image.name, text: (image) => image.name,
    cell: (image) => (image.readable ? <Link to={imageLink({ pool: image.pool, namespace: image.namespace, image: image.name })}>{image.name}</Link> : cell({ kind: 'text', text: image.name, tip: 'The name is not readable by the plugin: it has a character that the plugin does not put in a command.' })),
  },
  { id: 'pool', header: 'Pool', fit: 'fixed', width: 140, cell: (image) => image.pool, sortKey: (image) => image.pool, text: (image) => image.pool },
  { id: 'namespace', header: 'Namespace', fit: 'fixed', width: 120, cell: (image) => cell(text(image.namespace)), sortKey: (image) => image.namespace, defaultHidden: true },
  { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (image) => cell(unread(image) ?? text(formatBytes(image.size))), sortKey: (image) => (image.header_read ? image.size : undefined), sortKind: 'number' },
  { id: 'used', header: 'Used', fit: 'fixed', width: 112, align: 'end', cell: (image) => cell(usedCell(image)), sortKey: (image) => (image.header_read && image.used.state === 'measured' ? image.used.bytes : undefined), sortKind: 'number' },
  { id: 'snapshots', header: 'Snapshots', fit: 'fixed', width: 88, align: 'end', cell: (image) => cell(unread(image) ?? text(formatCount(image.snapshots))), sortKey: (image) => (image.header_read ? image.snapshots : undefined), sortKind: 'number' },
  { id: 'looks', header: 'Looks like', fit: 'flex', cell: (image) => cell(text(looksText(image))), sortKey: (image) => looksText(image), text: (image) => looksText(image) },
  { id: 'modified', header: 'Changed', fit: 'fixed', width: 160, cell: (image) => cell(text(timeWords(image.modified))), sortKey: (image) => image.modified, defaultHidden: true },
];

/** The pools whose images are left out, each with the reason, before the rows: three, and the count of the rest. */
function LeftOut({ pools }: { readonly pools: readonly PoolImages[] }) {
  const out = leftOut(pools);
  return (
    <>
      {out.slice(0, 3).map(({ pool, why }) => (
        <NoteView key={pool} words={{ ...why, title: `Pool ${pool}: ${why.title.charAt(0).toLowerCase()}${why.title.slice(1)}` }} />
      ))}
      {out.length > 3 ? <Notice tone="warning">{`${counted(out.length - 3, 'more pool', 'more pools')} left out: see the pools.`}</Notice> : null}
    </>
  );
}

/** What the list of images shows of an answer. Exported for its test. */
export function ImagesBody({ data, images, total, draft, onDraft, onSearch, searching, pool, onAllPools, more, loadingMore, below }: {
  readonly data: ImageList;
  /** Every image of the pages that were read, one after another. */
  readonly images: readonly Image[];
  readonly total: number;
  /** What the field says; `searching` is what the reader was asked for. */
  readonly draft: string;
  readonly onDraft: (value: string) => void;
  readonly onSearch: () => void;
  readonly searching: string;
  readonly pool: string | undefined;
  readonly onAllPools: (() => void) | undefined;
  readonly more: (() => void) | undefined;
  readonly loadingMore: boolean;
  /** What the pages after the first say, when one failed. */
  readonly below?: ReactNode;
}) {
  const words = told(data.part, IMAGES);
  if (images.length === 0 && searching === '' && words !== undefined && words.state !== 'partial') {
    return <ToldView words={words} />;
  }
  const shown = images.length === 0 && searching === '';
  return (
    <div className={local.page}>
      {words === undefined ? null : words.state === 'none' || words.state === 'reading' || words.state === 'not-read' ? <Notice tone="info">{words.title}</Notice> : <NoteView words={words} />}
      <LeftOut pools={data.pools} />
      <div className={local.toolbar}>
        <div className={local.search}>
          <SearchField label="Search block images" placeholder="Search by pool, namespace or name" value={draft} onValueChange={onDraft} onSubmit={onSearch} count={searching === '' ? '' : `${formatCount(total)} found`} />
        </div>
        {pool === undefined || onAllPools === undefined ? null : (
          <Button variant="ghost" size="row" onClick={onAllPools}>{`Pool ${pool} only: show all pools`}</Button>
        )}
      </div>
      {shown ? (
        <EmptyState compact icon="hard-drive" title={IMAGES.empty.title} hint={IMAGES.empty.hint} />
      ) : images.length === 0 ? (
        <EmptyState compact icon="search" title="No block image matches" hint={`Nothing of the pools that were read matches "${searching}".`} />
      ) : (
        <div className={local.table}>
          <DataTable label="Block images" rows={images} getRowKey={(image) => image.id} columns={IMAGE_COLUMNS} rowsAreImmutable />
        </div>
      )}
      {below}
      {images.length === 0 ? null : (
        <div className={local.footer}>
          <span>{total > images.length ? `${formatCount(images.length)} of ${formatCount(total)} listed` : `${formatCount(images.length)} listed`}</span>
          {more === undefined ? null : (
            <Button variant="ghost" size="row" busy={loadingMore} onClick={more}>{`Show more (${formatCount(total - images.length)} left)`}</Button>
          )}
        </div>
      )}
    </div>
  );
}

/** One page after the first: it reads its own answer and hands it up. */
function MorePage({ connection, params, cursor, onPage }: { readonly connection: CephConnection; readonly params: Readonly<Record<string, unknown>>; readonly cursor: string; readonly onPage: (cursor: string, list: ImageList | undefined) => void }) {
  const answer = useImagePage(connection, { ...params, cursor });
  const { data } = answer;
  useEffect(() => {
    if (data !== undefined) onPage(cursor, data);
  }, [data, cursor, onPage]);
  if (answer.state !== 'failed') return null;
  return <Notice tone="warning" title="The next images could not be read">{answerWords(answer, 'The cluster does not have them.')}</Notice>;
}

type Paged = { readonly key: string; readonly cursors: readonly string[]; readonly pages: ReadonlyMap<string, ImageList> };

function ImagesPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, setParams, openPage } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const { pool, namespace } = route.params;
  const [draft, setDraft] = useState('');
  const [search, setSearch] = useState('');
  useEffect(() => {
    const timer = setTimeout(() => setSearch(draft.trim()), SEARCH_DELAY);
    return () => clearTimeout(timer);
  }, [draft]);
  const params = { ...(pool === undefined || pool === '' ? {} : { pool }), ...(namespace === undefined || namespace === '' ? {} : { namespace }), ...(search === '' ? {} : { search }) };
  const key = JSON.stringify(params);
  const answer = useImagePage(connection, params);
  const [paged, setPaged] = useState<Paged>({ key, cursors: [], pages: new Map() });
  // What was read for another question is not part of this list.
  const now: Paged = paged.key === key ? paged : { key, cursors: [], pages: new Map() };
  const onPage = (cursor: string, list: ImageList | undefined) =>
    setPaged((before) => {
      const base = before.key === key ? before : { key, cursors: [], pages: new Map<string, ImageList>() };
      return list === undefined ? base : { ...base, pages: new Map(base.pages).set(cursor, list) };
    });
  const first = answer.data;
  const lists = first === undefined ? [] : [first, ...now.cursors.flatMap((cursor) => now.pages.get(cursor) ?? [])];
  const last = lists[lists.length - 1];
  const arrived = lists.length === now.cursors.length + 1;
  const next = arrived && last !== undefined && last.next_cursor !== '' ? last.next_cursor : undefined;
  const seen = new Set<string>();
  const images = lists.flatMap((list) => list.images).filter((image) => (seen.has(image.id) ? false : (seen.add(image.id), true)));
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <Answered answer={answer} cluster={cluster} what="The block images" notFound="This cluster does not serve block images.">
        {(data) => (
          <ImagesBody
            data={data} images={images} total={Math.max(data.total, images.length)}
            draft={draft} onDraft={setDraft} onSearch={() => setSearch(draft.trim())} searching={search}
            pool={pool === '' ? undefined : pool} onAllPools={pool === undefined || pool === '' ? undefined : () => setParams({})}
            more={next === undefined ? undefined : () => setPaged({ ...now, cursors: [...now.cursors, next] })}
            loadingMore={now.cursors.length > 0 && !arrived}
            below={now.cursors.map((cursor) => (
              <MorePage key={`${key}\u0000${cursor}`} connection={connection} params={params} cursor={cursor} onPage={onPage} />
            ))}
          />
        )}
      </Answered>
    );
  return (
    <StorageFrame label="Block images content" title={TITLE} subtitle={connection.name} icon="hard-drive" trouble={trouble} refresh={{ onSelect: answer.retry, ...(answer.data === undefined ? { disabledReason: 'The block images are not read yet.' } : {}) }}>
      {body}
    </StorageFrame>
  );
}

/** The block images of the cluster, by pool and namespace, read when the page opens. */
export const imagesPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'hard-drive', layout: 'frame', Body: ImagesPage } satisfies CustomPageV1;

const when = (iso: string): ReactNode => timeWords(iso) ?? 'Not known';

const imageName = (link: ImageLink): string => `${nameOf(link)}${link.snapshot === '' ? '' : `@${link.snapshot}`}${link.trash ? ' (in the trash)' : ''}`;

function Related({ link }: { readonly link: ImageLink }) {
  return link.trash || link.name === '' ? <span>{imageName(link)}</span> : <Link to={imageLink({ pool: link.pool, namespace: link.namespace, image: link.name })}>{imageName(link)}</Link>;
}

/** What one image shows. Exported for its test. */
export function ImageBody({ image }: { readonly image: Image }) {
  const why = measureWhy(image.used);
  const facts: KeyValueRow[] = [
    { label: 'Pool', value: <Link to={poolImagesLink(image.pool)}>{image.pool}</Link> },
    ...(image.namespace === '' ? [] : [{ label: 'Namespace', value: image.namespace }]),
    { label: 'Image id', value: image.image_id === '' ? undefined : image.image_id, mono: true },
    { label: 'Size', value: image.header_read ? formatBytes(image.size) : 'Not read yet' },
    { label: 'Used', value: !image.header_read ? 'Not read yet' : why === undefined ? measureText(image.used) : `Not measured: ${why}` },
    { label: 'Object size', value: image.header_read ? formatBytes(image.object_size) : undefined },
    { label: 'Format', value: image.header_read ? `${image.format}` : undefined },
    { label: 'Data pool', value: image.data_pool === '' ? undefined : image.data_pool },
    { label: 'Features', value: image.features.length === 0 ? undefined : image.features.join(', ') },
    { label: 'Created', value: image.created === '' ? undefined : when(image.created) },
    { label: 'Changed', value: image.modified === '' ? undefined : when(image.modified) },
    { label: 'Looks like', value: looksText(image) === '' ? undefined : looksText(image) },
  ];
  return (
    <div className={local.detail}>
      {image.header_read ? null : <Notice tone="info">The header of this image is still being read. This page updates by itself.</Notice>}
      {image.flags.length === 0 ? null : <Notice tone="warning" title="Ceph marks this image">{image.flags.join(', ')}</Notice>}
      <SectionCard title="Image" pad>
        <KeyValue labelWidth={130} rows={facts} />
      </SectionCard>
      <SectionCard title="Snapshots" count={image.snapshots}>
        {image.snapshot_list.length === 0 ? (
          <p className={local.muted}>{image.snapshots === 0 ? 'It has no snapshot.' : 'The snapshots are not read yet.'}</p>
        ) : (
          <DataTable
            label={`Snapshots of ${image.name}`} rows={image.snapshot_list} getRowKey={(snap) => `${snap.id}`} rowsAreImmutable
            columns={[
              { id: 'name', header: 'Name', fit: 'id', required: true, cell: (snap) => snap.name, sortKey: (snap) => snap.name, text: (snap) => snap.name },
              { id: 'kind', header: 'Kind', fit: 'fixed', width: 80, cell: (snap) => snap.kind },
              { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (snap) => formatBytes(snap.size), sortKey: (snap) => snap.size, sortKind: 'number' },
              { id: 'used', header: 'Used', fit: 'fixed', width: 112, align: 'end', cell: (snap) => cell({ kind: 'text', text: measureText(snap.used), ...(measureWhy(snap.used) === undefined ? {} : { tip: measureWhy(snap.used) as string }) }) },
              { id: 'protected', header: 'Protected', fit: 'fixed', width: 88, cell: (snap) => (snap.protected ? 'yes' : 'no') },
              { id: 'created', header: 'Created', fit: 'flex', cell: (snap) => timeWords(snap.created) ?? '' },
            ]}
          />
        )}
      </SectionCard>
      <SectionCard title="Parent and clones" pad>
        <KeyValue
          labelWidth={130}
          rows={[
            { label: 'Parent', value: image.parent === undefined ? (image.header_read ? 'None: it is not a clone' : 'Not read yet') : <Related link={image.parent} /> },
            { label: 'Clones', value: !image.children_read ? 'Not read yet' : image.children.length === 0 ? 'None' : <span>{image.children.map((link, i) => [i === 0 ? '' : ', ', <Related key={link.id} link={link} />])}</span> },
          ]}
        />
      </SectionCard>
      <SectionCard title="Open by" count={image.watchers_read ? image.watchers.length : undefined} pad>
        {!image.watchers_read ? (
          <p className={local.muted}>Not read yet.</p>
        ) : image.watchers.length === 0 ? (
          <p className={local.muted}>No client has this image open.</p>
        ) : (
          <KeyValue labelWidth={160} rows={image.watchers.map((watcher, i) => ({ id: `${i}`, label: watcher.client, value: watcher.address === '' ? undefined : watcher.address, mono: true }))} />
        )}
      </SectionCard>
      {image.mirroring === undefined ? null : (
        <SectionCard title="Mirroring" pad>
          <KeyValue labelWidth={130} rows={[{ label: 'Mode', value: image.mirroring.mode }, { label: 'State', value: image.mirroring.state }, { label: 'Role', value: <Status role={image.mirroring.primary ? 'healthy' : 'info'}>{image.mirroring.primary ? 'Primary' : 'Not primary'}</Status> }]} />
        </SectionCard>
      )}
    </div>
  );
}

function ImagePage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, openPage } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const { pool, namespace = '', image: name } = route.params;
  const answer = useImage(connection, pool === undefined || name === undefined ? undefined : { pool, namespace, image: name });
  const body =
    pool === undefined || name === undefined ? (
      <EmptyState compact icon="hard-drive" title="No image is named" hint="Open an image from the list of block images." action={{ label: 'Block images', onSelect: () => openPage?.({ page: IMAGES_PAGE }) }} />
    ) : connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <Answered answer={answer} cluster={cluster} what="The image" notFound="This image does not exist any more. It may have been removed or renamed.">
        {(data) => <ImageBody image={data} />}
      </Answered>
    );
  return (
    <StorageFrame
      label="Block image content" title={name ?? TITLE} subtitle={connection.name} icon="hard-drive" trouble={trouble}
      facts={pool === undefined ? [] : [{ text: [pool, namespace].filter((part) => part !== '').join('/') }]}
      refresh={{ onSelect: answer.retry, ...(answer.data === undefined ? { disabledReason: 'The image is not read yet.' } : {}) }}
    >
      {body}
    </StorageFrame>
  );
}

/** One image: its header, snapshots, clones and the clients that have it open. */
export const imageDetailPage = { kind: 'custom', scope: 'connection', title: 'Block image', icon: 'hard-drive', layout: 'frame', Body: ImagePage } satisfies CustomPageV1;
