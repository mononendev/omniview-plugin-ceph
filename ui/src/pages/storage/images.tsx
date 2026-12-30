import { Button, CellView, DataTable, EmptyState, KeyValue, Link, Notice, SearchField, SectionCard, Status, type Cell, type DataTableColumn, type KeyValueRow } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useEffect, useState, type ReactNode } from 'react';

import { counted, formatBytes, formatCount, timeWords } from '../../ceph';
import { useCluster } from '../../data/useCluster';
import { useListed } from '../../data/useListed';
import { rowsOf, STORAGE_ACTIONS, useImage, useImagePage, usePages, type Image, type ImageLink, type ImagePage, type OpenedImage, type PoolImages, type StoragePart } from '../../data/useStorage';
import { IMAGE_TYPE, IMAGES_PAGE, imageLink, poolImagesLink } from '../../kinds/storage';
import { NotOpen } from '../../parts/NotOpen';
import { text } from '../../kinds/cells';
import local from './storage.module.css';
import { MorePage, NoteView, readWords, StorageAnswered, StorageFrame, ToldView, StillReading } from './parts';
import { IMAGES, leftOut, measureText, measureWhy, partLine, told } from './words';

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
const UNREADABLE: Cell = { kind: 'text', text: 'Not read', tip: 'The name is not readable by the plugin: it is never put in a command, so its header is not read.' };
const unread = (image: Image): Cell | undefined =>
  image.header_read ? undefined : !image.readable ? UNREADABLE : { kind: 'text', text: 'Not read yet', tip: 'The headers are read in rounds, for the images that are listed. This page asks again.' };

/** The pool of an image, with its namespace: two images of one name in two namespaces are two images. */
export const placeOf = (image: Pick<Image, 'pool' | 'namespace'>): string => (image.namespace === '' ? image.pool : `${image.pool}/${image.namespace}`);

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
  { id: 'pool', header: 'Pool', fit: 'fixed', width: 160, cell: (image) => placeOf(image), sortKey: placeOf, text: placeOf },
  { id: 'namespace', header: 'Namespace', fit: 'fixed', width: 120, cell: (image) => cell(text(image.namespace)), sortKey: (image) => image.namespace, defaultHidden: true },
  { id: 'size', header: 'Size', fit: 'fixed', width: 96, align: 'end', cell: (image) => cell(unread(image) ?? text(formatBytes(image.size))), sortKey: (image) => (image.header_read ? image.size : undefined), sortKind: 'number' },
  { id: 'used', header: 'Used', fit: 'fixed', width: 112, align: 'end', cell: (image) => cell(usedCell(image)), sortKey: (image) => (image.header_read && image.used.state === 'measured' ? image.used.bytes : undefined), sortKind: 'number' },
  { id: 'snapshots', header: 'Snapshots', fit: 'fixed', width: 88, align: 'end', cell: (image) => cell(unread(image) ?? text(formatCount(image.snapshots))), sortKey: (image) => (image.header_read ? image.snapshots : undefined), sortKind: 'number' },
  { id: 'looks', header: 'Looks like', fit: 'flex', cell: (image) => cell(text(looksText(image))), sortKey: (image) => looksText(image), text: (image) => looksText(image) },
  { id: 'modified', header: 'Changed', fit: 'fixed', width: 160, cell: (image) => cell(text(timeWords(image.modified))), sortKey: (image) => image.modified, defaultHidden: true },
];

/** The pools whose images are left out, each with the reason, before the rows: three, and the count of the rest. */
function LeftOut({ pools, said }: { readonly pools: readonly PoolImages[]; readonly said: string }) {
  // A reason that the part of the page says already is not said again.
  const out = leftOut(pools).filter(({ pool }) => {
    const reason = pools.find((p) => p.pool === pool)?.part.reason ?? '';
    return reason === '' || !said.includes(reason);
  });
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
export function ImagesBody({ data, images, total, draft, onDraft, onSearch, searching, pool, onAllPools, more, loadingMore, below, stopped }: {
  /** Set when the page gave up asking again: reads again. */
  readonly stopped?: (() => void) | undefined;
  readonly data: ImagePage;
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
      {data.pending > 0 ? <StillReading text={`The headers of ${counted(data.pending, 'image', 'images')} on this page are still being read.`} stopped={stopped} /> : null}
      <LeftOut pools={data.pools} said={data.part.reason} />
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
          <span>{`${total > images.length ? `${formatCount(images.length)} of ${formatCount(total)} listed` : `${formatCount(images.length)} listed`}${readWords(data.part.read_at)}`}</span>
          {more === undefined ? null : (
            <Button variant="ghost" size="row" busy={loadingMore} onClick={more}>{`Show more (${formatCount(total - images.length)} left)`}</Button>
          )}
        </div>
      )}
    </div>
  );
}

function ImagesPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, setParams, openPage } = context;
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, IMAGE_TYPE);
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
  const pages = usePages<ImagePage>(key, answer.data);
  const images = rowsOf(connection.connection, 'image', pages.lists, (list) => list.images);
  const body =
    connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The block images" notFound="This cluster has no such pool with the application rbd.">
        {(data) => (
          <ImagesBody
            data={data} images={images} total={Math.max(data.total, images.length)}
            draft={draft} onDraft={setDraft} onSearch={() => setSearch(draft.trim())} searching={search}
            pool={pool === '' ? undefined : pool} onAllPools={pool === undefined || pool === '' ? undefined : () => setParams({})}
            more={pages.more} loadingMore={pages.loadingMore}
            below={pages.cursors.map((cursor) => (
              <MorePage<ImagePage> key={`${key}\u0000${cursor}`} connection={connection} action={STORAGE_ACTIONS.images} params={params} cursor={cursor} onPage={pages.onPage} what="images" />
            ))}
          />
        )}
      </StorageAnswered>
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

/** The line under a section whose part was not read whole. */
function PartNote({ part }: { readonly part: StoragePart }) {
  const line = partLine(part);
  return line === undefined ? null : <p className={local.muted}>{line}</p>;
}

/** What one opened image shows: each part as it was read, and why one is missing. Exported for its test. */
export function ImageBody({ opened, stopped }: { readonly opened: OpenedImage; readonly stopped?: (() => void) | undefined }) {
  const { image } = opened;
  const why = measureWhy(image.used);
  const usedLine = partLine(opened.used);
  const facts: KeyValueRow[] = [
    { label: 'Pool', value: <Link to={poolImagesLink(image.pool)}>{image.pool}</Link> },
    ...(image.namespace === '' ? [] : [{ label: 'Namespace', value: image.namespace }]),
    { label: 'Image id', value: image.image_id === '' ? undefined : image.image_id, mono: true },
    { label: 'Size', value: image.header_read ? formatBytes(image.size) : 'Not read yet' },
    { label: 'Used', value: !image.header_read ? 'Not read yet' : why === undefined ? measureText(image.used) : `Not measured: ${usedLine ?? why}` },
    { label: 'Object size', value: image.header_read ? formatBytes(image.object_size) : undefined },
    { label: 'Format', value: image.header_read ? `${image.format}` : undefined },
    { label: 'Data pool', value: image.data_pool === '' ? undefined : image.data_pool },
    { label: 'Features', value: image.features.length === 0 ? undefined : image.features.join(', ') },
    { label: 'Created', value: image.created === '' ? undefined : when(image.created) },
    { label: 'Changed', value: image.modified === '' ? undefined : when(image.modified) },
    { label: 'Looks like', value: opened.looks_like_note === '' ? undefined : opened.looks_like_note },
  ];
  return (
    <div className={local.detail}>
      {image.header_read ? null : <StillReading text="The header of this image is still being read." stopped={stopped} />}
      {image.flags.length === 0 ? null : <Notice tone="warning" title="Ceph marks this image">{image.flags.join(', ')}</Notice>}
      <SectionCard title="Image" pad>
        <KeyValue labelWidth={130} rows={facts} />
      </SectionCard>
      <SectionCard title="Snapshots" count={image.snapshots}>
        {opened.snapshots.state !== 'ok' ? (
          <PartNote part={opened.snapshots} />
        ) : image.snapshot_list.length === 0 ? (
          <p className={local.muted}>It has no snapshot.</p>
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
            { label: 'Clones', value: !image.children_read ? (partLine(opened.children) ?? 'Not read yet') : image.children.length === 0 ? 'None' : <span>{image.children.map((link, i) => [i === 0 ? '' : ', ', <Related key={link.id} link={link} />])}</span> },
          ]}
        />
      </SectionCard>
      <SectionCard title="Open by" count={image.watchers_read ? image.watchers.length : undefined} pad>
        {!image.watchers_read ? (
          <PartNote part={opened.watchers.state === 'ok' ? { ...opened.watchers, state: 'partial' } : opened.watchers} />
        ) : image.watchers.length === 0 ? (
          <p className={local.muted}>No client has this image open.</p>
        ) : (
          <>
            <KeyValue labelWidth={160} rows={image.watchers.map((watcher, i) => ({ id: `${i}`, label: watcher.client, value: watcher.address === '' ? undefined : watcher.address, mono: true }))} />
            {opened.sensitive ? null : <p className={local.muted}>Their addresses are shown only with sensitive: true in the cluster file.</p>}
          </>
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
  const { connection, trouble } = useCluster(plugin, route.connection);
  useListed(connection, IMAGE_TYPE);
  const { pool, namespace = '', image: name } = route.params;
  const answer = useImage(connection, pool === undefined || name === undefined ? undefined : { pool, namespace, image: name });
  const body =
    pool === undefined || name === undefined ? (
      <EmptyState compact icon="hard-drive" title="No image is named" hint="Open an image from the list of block images." action={{ label: 'Block images', onSelect: () => openPage?.({ page: IMAGES_PAGE }) }} />
    ) : connection.status === 'failed' ? (
      <NotOpen connection={connection} openPage={openPage} />
    ) : (
      <StorageAnswered answer={answer} what="The image" notFound="This image does not exist any more. It may have been removed, renamed or moved to the trash.">
        {(data) => <ImageBody opened={data} stopped={answer.stopped ? answer.retry : undefined} />}
      </StorageAnswered>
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
