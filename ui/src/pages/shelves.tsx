import { Button, DataTable, EmptyState, Link, Notice, PageHeader, SectionCard, Stack, StatStrip, Status, ViewFrame, type DataTableColumn, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { jsonToValue, runAction } from '@omniviewdev/runtime/ui/v2';
import { useState, type ReactNode } from 'react';

import { counted, formatCount, timeWords, type ClusterBody, type OSDPlace, type Shelf, type ShelfHost, type Shelves } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useAnswer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useRecords } from '../data/useRecords';
import { useShelves } from '../data/useShelves';
import { ACTIONS, BROKER_ACTIONS, CLUSTER_TYPE, SHELVES_PAGE } from '../ids';
import { osdLink, simulateLink } from '../links';
import { carefulWords, holdsLast, isAged } from '../model/pull';
import { brokerWords, byReason, canRetry, canStop, drivesOf, foldLooks, hostState, namesOf, slotsLine, withoutDB } from '../model/shelves';
import { ActionList } from '../parts/ActionList';
import { Banner } from '../parts/Banner';
import { BehindDrives } from '../parts/BehindDrives';
import { BrokerKept } from '../parts/BrokerKept';
import { CommandList } from '../parts/CommandList';
import { LookList } from '../parts/LookList';
import { NotOpen } from '../parts/NotOpen';
import styles from '../parts/parts.module.css';
import { Answered, answerWords } from '../parts/Shared';
import shelf from '../parts/shelf.module.css';
import { ShelfSlots } from '../parts/ShelfSlots';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Shelves';

/** The slots of one shelf, read when its card is open: a cluster can have many shelves. */
function Slots({ connection, cluster, item, noDB, since, selected, asked, onSelect }: {
  readonly connection: CephConnection;
  readonly cluster: ClusterBody | undefined;
  readonly item: Shelf;
  readonly noDB: ReadonlySet<number>;
  readonly since: number;
  readonly selected: string | undefined;
  readonly asked: number;
  readonly onSelect: (slot: string) => void;
}) {
  const answer = useShelves(connection, { shelf: item.id, ...(since === 0 ? {} : { since }) });
  return (
    <Answered answer={answer} cluster={cluster} aged={false} what="The slots" notFound="The hosts do not report this shelf any more.">
      {(data) => {
        const own = data.shelves.find((shelf) => shelf.id === item.id);
        // A shelf whose drives are concluded from the RAID controller lists drives, not slots.
        if (own?.controller !== undefined) return <BehindDrives controller={own.controller} drives={drivesOf(data)} sensitive={data.sensitive} />;
        return <ShelfSlots name={item.name} slots={own?.slots ?? []} drives={drivesOf(data)} sensitive={data.sensitive} aged={isAged(answer, cluster)} flags={cluster?.flags ?? []} noDB={noDB} selected={selected} asked={asked} onSelect={onSelect} />;
      }}
    </Answered>
  );
}

function ShelfCard({ item, unread, openPage, collapse, children }: { readonly item: Shelf; readonly unread: ReadonlySet<number>; readonly openPage: CustomPageContextV1['openPage']; readonly collapse: { readonly open: boolean; readonly onOpenChange: (open: boolean) => void }; readonly children: ReactNode }) {
  // The notes of the shelf tell of the hosts that were not read.
  const lost = item.unplaced.filter((id) => !unread.has(id));
  return (
    <SectionCard title={item.name} meta={counted(item.osds.length, 'OSD')} collapse={collapse} pad>
      <div className={styles.pane}>
        <div className={shelf.where}>
          <p className={styles.prose}>{`${slotsLine(item)}. ${item.hosts.length > 1 ? `Shared by ${item.hosts.join(' and ')}.` : `In ${item.hosts[0] ?? 'no host'}.`}`}</p>
          <Button
            size="row"
            variant="ghost"
            {...(item.osds.length === 0 ? { disabledReason: 'No known OSD has a device in this shelf.' } : {})}
            onClick={() => openPage?.(simulateLink({ shelves: [item.id], mode: 'permanent' }))}
          >
            Simulate its loss
          </Button>
        </div>
        {item.controller === undefined ? null : <Notice tone="info">{item.controller.note}</Notice>}
        {item.notes.map((note) => (
          <Notice key={note} tone="info">{note}</Notice>
        ))}
        {lost.length === 0 ? null : (
          <Notice tone="warning">{`Not every device of ${namesOf(lost)} has a known slot: it may be in this shelf, and a slot can then be used by an OSD that is not shown.`}</Notice>
        )}
        {item.slot_count === 0 && item.controller === undefined ? null : children}
      </div>
    </SectionCard>
  );
}

function hostColumns(retry: (host: ShelfHost) => void, stop: ((host: ShelfHost) => void) | undefined, noticed: ReadonlySet<string>, busy: string | undefined, openPage: CustomPageContextV1['openPage']): ReadonlyArray<DataTableColumn<ShelfHost>> {
  return [
    { id: 'name', header: 'Host', fit: 'id', cell: (host) => host.name, sortKey: (host) => host.name, text: (host) => host.name },
    {
      id: 'state', header: 'Drives', fit: 'fixed', width: 180,
      cell: (host) => {
        const state = hostState(host);
        return <Status role={state.role}>{state.label}</Status>;
      },
    },
    { id: 'osds', header: 'OSDs', fit: 'fixed', width: 64, align: 'end', cell: (host) => host.osds.length, sortKey: (host) => host.osds.length, sortKind: 'number' },
    { id: 'shelves', header: 'Shelves', fit: 'fixed', width: 72, align: 'end', cell: (host) => (host.state === 'read' ? host.shelves.length : ''), sortKey: (host) => host.shelves.length, sortKind: 'number' },
    {
      id: 'why', header: 'Why not read, or when', fit: 'flex',
      cell: (host) => (host.state === 'read' ? (timeWords(host.read_at) ?? '') : [host.reason, host.fix].filter((part) => part !== undefined && part !== '').join(' ')),
      text: (host) => host.reason ?? '',
    },
    {
      id: 'act', header: '', fit: 'fixed', width: 220, align: 'end',
      cell: (host) =>
        canRetry(host) ? (
          <Button size="row" variant="ghost" busy={busy === host.name} {...(busy === undefined ? {} : { disabledReason: 'The broker of another host is being started.' })} onClick={() => retry(host)}>
            Try again
          </Button>
        ) : canStop(host) && stop !== undefined && !noticed.has(host.name) ? (
          <Button size="row" onClick={() => stop(host)}>
            Cancel the broker upload
          </Button>
        ) : host.state === 'read' && host.behind.length > 0 && openPage !== undefined ? (
          <Button size="row" variant="ghost" onClick={() => openPage(simulateLink({ behind: [host.name], mode: 'permanent' }))}>
            Simulate the loss of its disks
          </Button>
        ) : null,
    },
  ];
}

/** OSDs whose devices are not all known: each reason once, with its OSDs. */
function Unplaced({ osds, more }: { readonly osds: readonly OSDPlace[]; readonly more: number }) {
  const open = osds.filter((osd) => !osd.known);
  if (open.length === 0) return null;
  const groups = byReason(open, (osd) => `${osd.host === undefined ? '' : `On ${osd.host}: `}${osd.reason ?? 'not known'}`);
  return (
    <SectionCard title="OSDs that are not placed" count={open.length + more}>
      <ul className={styles.actions} aria-label="OSDs that are not placed">
        {groups.map(({ reason, items }) => (
          <li key={reason} className={styles.action}>
            <p className={styles.prose}>{reason}</p>
            <span className={styles.subjects}>
              {items.slice(0, 24).map((osd) => (
                <Link key={osd.id} to={osdLink(osd.id)}>{`osd.${osd.id}`}</Link>
              ))}
              {items.length > 24 ? <span>{`and ${items.length - 24} more`}</span> : null}
            </span>
          </li>
        ))}
        {more > 0 ? <li className={styles.action}><p className={styles.prose}>{`${formatCount(more)} more are not listed.`}</p></li> : null}
      </ul>
    </SectionCard>
  );
}

/** What a host that is still read is doing, in the words of its upload, or that it waits its turn. */
const readingWords = (host: ShelfHost): string => (host.reason !== undefined && host.reason !== '' ? host.reason : `Reading the drives of ${host.name}.`);

/** At most this many hosts that are being read have a notice of their own at the top of the page; the others are in the table of the hosts. */
export const NOTICED = 6;

/** A sentence that ends: the words of a start end with a full stop, an ellipsis or a number. */
const sentence = (words: string): string => (/[.…]$/.test(words) ? words : `${words}.`);

/** Hosts that are being read, each with how far it is, and hosts that were not read, before anything that could be taken for the whole. */
function Unread({ hosts, onStop }: { readonly hosts: readonly ShelfHost[]; readonly onStop: ((host: ShelfHost) => void) | undefined }) {
  const reading = hosts.filter((host) => host.state === 'reading');
  const noticed = reading.slice(0, NOTICED);
  const unread = hosts.filter((host) => host.state !== 'read' && host.state !== 'reading');
  return (
    <>
      {noticed.map((host) => (
        <Notice
          key={host.name}
          tone="info"
          title={host.name}
          actions={
            canStop(host) && onStop !== undefined ? (
              <Button size="row" onClick={() => onStop(host)}>
                Cancel the broker upload
              </Button>
            ) : undefined
          }
        >
          {`${sentence(readingWords(host))} What is shown is not complete; this page updates by itself.`}
        </Notice>
      ))}
      {reading.length > NOTICED ? <Notice tone="info">{`${counted(reading.length - NOTICED, 'more host', 'more hosts')} still being read: see Hosts below.`}</Notice> : null}
      {unread.slice(0, 3).map((host) => (
        <Notice key={host.name} tone="warning">{`${host.name} is not read: ${[host.reason, host.fix].filter((part) => part !== undefined && part !== '').join(' ') || 'no reason was given.'}${host.osds.length === 0 ? '' : ` Where the disks of its ${counted(host.osds.length, 'OSD')} are is not known.`}`}</Notice>
      ))}
      {unread.length > 3 ? <Notice tone="warning">{`${counted(unread.length - 3, 'more host', 'more hosts')} not read: see Hosts below.`}</Notice> : null}
    </>
  );
}

/** A press of Try again for the broker of a host: one request for each press. */
type Press = { readonly host: string; readonly at: number };

/** At most this many shelves are open at first. */
const OPEN = 3;

/** What the page shows of an answer. Exported for its test. */
export function ShelvesBody({ data, careful, aged, flags, openPage, onRetry, onStop, brokerOf, busy, error, at, onShow, slotsOf }: {
  readonly data: Shelves;
  /** Why the verdicts are more careful than they need to be. */
  readonly careful?: string | undefined;
  readonly aged: boolean;
  readonly flags: readonly string[];
  readonly openPage: CustomPageContextV1['openPage'];
  readonly onRetry: (host: ShelfHost) => void;
  /** Ends the start of a host's broker, for the person who presses Cancel the broker upload. */
  readonly onStop?: ((host: ShelfHost) => void) | undefined;
  /** The section of what the hosts keep of the broker. */
  readonly brokerOf?: ((hosts: readonly ShelfHost[]) => ReactNode) | undefined;
  readonly busy: string | undefined;
  readonly error: string | undefined;
  /** The slot that is shown. */
  readonly at: { readonly shelf: string; readonly slot: string } | undefined;
  readonly onShow: (shelf: string, slot: string) => void;
  readonly slotsOf: (item: Shelf, asked: number, noDB: ReadonlySet<number>) => ReactNode;
}) {
  const [turned, setTurned] = useState<ReadonlyMap<string, boolean>>(new Map());
  const [asked, setAsked] = useState(0);
  const columns = hostColumns(onRetry, onStop, new Set(data.hosts.filter((host) => host.state === 'reading').slice(0, NOTICED).map((host) => host.name)), busy, openPage);
  const off = brokerWords(data);
  if (off !== undefined) {
    return <EmptyState icon="server" title={off.title} hint={off.hint} />;
  }
  const turn = (id: string, open: boolean) => setTurned((now) => new Map(now).set(id, open));
  const urgent = [...new Set(data.look.flatMap((look) => (look.shelf === undefined ? [] : [look.shelf])))];
  const first = new Set([...new Set([...urgent, ...data.shelves.map((item) => item.id)])].slice(0, OPEN));
  const read = data.hosts.filter((host) => host.state === 'read').length;
  const busyHosts = data.hosts.filter((host) => host.state === 'reading').length;
  const uploading = data.hosts.filter((host) => host.state === 'reading' && host.upload?.phase === 'uploading').length;
  const busyWords = [uploading === 0 ? '' : `${uploading} uploading`, busyHosts - uploading === 0 ? '' : `${busyHosts - uploading} being read`].filter((part) => part !== '').join(', ');
  const unread = new Set(data.hosts.flatMap((host) => (host.state === 'read' ? [] : host.osds)));
  // Told once for all shelves. The OSDs of a host that was not read are told with the host.
  const roaming = data.anywhere.filter((id) => !unread.has(id));
  const noDB = withoutDB(data.look);
  // A disk that must stay, and that nobody can point to: told once for all shelves.
  const lost = [...new Set(data.look.flatMap((look) => (look.slot === undefined && holdsLast(look.pull) ? look.osds.flatMap((osd) => (osd.role === 'data' ? [osd.id] : [])) : [])))];
  const looks = foldLooks(data.look).listed.length + (data.more_look ?? 0);
  const whole = !aged && read === data.hosts.length && data.unplaced === 0;
  const stats: StatItem[] = [
    { label: 'Disks to look at', value: formatCount(looks), ...(looks === 0 ? {} : { tone: data.look.some((look) => look.why === 'down' || look.why === 'db_down' || look.why === 'last_copy') ? ('error' as const) : ('warning' as const) }) },
    { label: 'Shelves', value: formatCount(data.shelves.length) },
    { label: 'OSDs placed', value: `${data.placed} / ${data.placed + data.unplaced}`, ...(data.unplaced > 0 ? { tone: 'warning' as const } : {}) },
    { label: 'Hosts read', value: `${read} / ${data.hosts.length}${busyWords === '' ? '' : `, ${busyWords}`}`, ...(read + busyHosts < data.hosts.length ? { tone: 'warning' as const } : {}) },
  ];
  return (
    <Stack gap={12}>
      <StatStrip label="Shelves in numbers" items={stats} />
      {lost.length === 0 ? null : (
        <>
          <Notice tone="error" title={`Before you pull any disk, make sure that it is not the disk of ${namesOf(lost, 6)}`}>
            {`${lost.length === 1 ? 'It' : 'Each of them'} may hold the last copy of some data, and ${lost.length === 1 ? 'its slot is' : 'their slots are'} not known. Ceph names the serial number of its disk:`}
          </Notice>
          <CommandList commands={lost.slice(0, 6).map((id) => `ceph device ls-by-daemon osd.${id}`)} />
        </>
      )}
      <Unread hosts={data.hosts} onStop={onStop} />
      {roaming.length === 0 ? null : <Notice tone="warning">{`Where the disks of ${namesOf(roaming)} are is not known: they may be in any shelf, and a slot can be used by one of them without showing it.`}</Notice>}
      {careful === undefined ? null : <Notice tone="warning">{careful}</Notice>}
      {error === undefined ? null : <Notice tone="warning">{`The broker could not be asked to start again: ${error}`}</Notice>}
      <SectionCard title="Disks to look at" count={looks}>
        {looks === 0 ? (
          <div className={styles.pad}>
            <Status role={whole ? 'healthy' : 'info'}>{whole ? 'No OSD is down or out, and no shelf holds a drive that its hosts do not see' : data.hosts.some((host) => host.state === 'reading') ? 'Nothing was found so far: hosts are still being read' : aged ? 'Nothing was found, but the data is old' : 'Nothing was found in what was read. Not everything was read'}</Status>
          </div>
        ) : (
          <LookList
            looks={data.look}
            more={data.more_look ?? 0}
            sensitive={data.sensitive}
            aged={aged}
            flags={flags}
            onTogether={openPage === undefined ? undefined : (osds, partial) => openPage(simulateLink({ osds, partial, mode: 'permanent' }))}
            onShow={(shelfID, slot) => {
              turn(shelfID, true);
              setAsked((count) => count + 1);
              onShow(shelfID, slot);
            }}
          />
        )}
      </SectionCard>
      {data.actions.length === 0 ? null : (
        <SectionCard title="Next actions" count={data.actions.length} meta="CRUSH and the shelves the disks are in">
          <ActionList label="Next actions for the shelves" actions={data.actions} />
        </SectionCard>
      )}
      {data.shelves.length === 0 ? (
        <EmptyState compact icon="server" title="No shelf is known" hint={busyHosts > 0 ? `${counted(busyHosts, 'host')} still being read: see above.` : read === 0 ? 'No host was read.' : 'The hosts that were read report no enclosure. Drives inside a server without a backplane that reports slots have no shelf.'} />
      ) : (
        data.shelves.map((item) => (
          <ShelfCard key={item.id} item={item} unread={unread} openPage={openPage} collapse={{ open: turned.get(item.id) ?? (first.has(item.id) || at?.shelf === item.id), onOpenChange: (open) => turn(item.id, open) }}>
            {slotsOf(item, at?.shelf === item.id ? asked : 0, noDB)}
          </ShelfCard>
        ))
      )}
      <Unplaced osds={data.osds} more={data.more_osds ?? 0} />
      <SectionCard title="Hosts" count={data.hosts.length}>
        <DataTable label="Hosts that carry OSDs" rows={data.hosts} getRowKey={(host) => host.name} columns={columns} />
      </SectionCard>
      {brokerOf === undefined ? null : brokerOf(data.hosts)}
      <p className={`${styles.prose} ${styles.muted}`}>
        The slots are in the order of their numbers. This is not how the front of a shelf looks: no host reports that. The broker reads the files of the kernel on each host and sends no command to a drive or a shelf.
      </p>
    </Stack>
  );
}

function ShelvesPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, setParams } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  // A read of the drives again is the same question with a later `since`: what was read before it is not used, and what is read for it is, while the cluster changes.
  const [since, setSince] = useState<number>();
  // Try again lets the broker of a host start again; once it is let, the drives are read again from that press on.
  const [press, setPress] = useState<Press>();
  const retried = useAnswer<{ readonly host: string }>(connection, ACTIONS.shelvesRetry, press);
  const retriedAt = press !== undefined && retried.state === 'ready' ? press.at : 0;
  const after = Math.max(since ?? 0, retriedAt);
  const answer = useShelves(connection, after === 0 ? {} : { since: after });
  const { shelf: atShelf, slot: atSlot } = route.params;
  const show = (shelfID: string, slot: string) => setParams({ shelf: shelfID, slot });
  const refresh = () => setSince(Date.now());
  const busy = press !== undefined && retried.state === 'loading' ? press.host : undefined;
  const error = press !== undefined && retried.state === 'failed' ? answerWords(retried, 'This cluster does not have this host.') : undefined;
  const reference = useRecords(connection, CLUSTER_TYPE).records[0]?.record.reference;
  // Cancel the broker upload ends the start of a host's broker at once; the backend then holds the host until Try again.
  const stop = (host: ShelfHost) => {
    if (reference === undefined || connection.connection === undefined) return;
    void runAction({ pluginID: connection.plugin, request: { route: { connection: connection.connection }, reference, action: BROKER_ACTIONS.stop, input: jsonToValue({ host: host.name }) } }).then(() => answer.retry());
  };
  const slotsOf = (item: Shelf, asked: number, noDB: ReadonlySet<number>) => (
    <Slots connection={connection} cluster={cluster} item={item} noDB={noDB} since={after} selected={atShelf === item.id ? atSlot : undefined} asked={asked} onSelect={(slot) => show(item.id, slot)} />
  );
  let body;
  if (connection.status === 'failed') {
    body = <NotOpen connection={connection} openPage={context.openPage} />;
  } else {
    body = (
      <Answered answer={answer} cluster={cluster} what="The shelves">
        {(data) => <ShelvesBody data={data} careful={carefulWords(cluster)} aged={isAged(answer, cluster)} flags={cluster?.flags ?? []} openPage={context.openPage} onRetry={(host) => setPress({ host: host.name, at: Date.now() })} onStop={stop} brokerOf={(hosts) => <BrokerKept connection={connection} hosts={hosts} onChanged={() => answer.retry()} />} busy={busy} error={error} at={atShelf === undefined || atSlot === undefined ? undefined : { shelf: atShelf, slot: atSlot }} onShow={show} slotsOf={slotsOf} />}
      </Answered>
    );
  }
  return (
    <ViewFrame
      label="Shelves content"
      header={
        <PageHeader
          title={TITLE}
          subtitle={connection.name ?? PLUGIN_NAME}
          tile={{ icon: 'server', tone: TILE.tone }}
          facts={[{ text: 'Read from the kernel of each host' }]}
          {...(answer.data !== undefined && answer.data.broker !== 'on'
            ? {}
            : { commands: { secondary: [{ id: 'refresh', label: 'Read the drives again', icon: 'refresh', onSelect: refresh, ...(answer.data === undefined ? { disabledReason: 'The shelves are not read yet.' } : {}) }] } })}
        />
      }
    >
      <div className={styles.container}>
        {trouble === undefined ? null : <Banner trouble={trouble} />}
        {body}
      </div>
    </ViewFrame>
  );
}

/** Which shelf and slot each OSD's drives are in, and what is not known. */
export const shelvesPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'server', layout: 'frame', Body: ShelvesPage } satisfies CustomPageV1;

export { SHELVES_PAGE };
