import { Button, DataTable, EmptyState, Link, Notice, PageHeader, SectionCard, Stack, StatStrip, Status, ViewFrame, type DataTableColumn, type StatItem } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useState } from 'react';

import { counted, formatCount, formatPercent, timeWords, type OSDPlace, type Shelf, type ShelfHost, type ShelfSlot, type Shelves } from '../ceph';
import { useAnswer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { ACTIONS, SHELVES_PAGE } from '../ids';
import { osdLink, simulateLink } from '../links';
import { brokerWords, canRetry, hostState, placedLine, placeReason, ROLE_WORDS, slotName, slotState } from '../model/shelves';
import { ActionList } from '../parts/ActionList';
import { Banner } from '../parts/Banner';
import { NotOpen } from '../parts/NotOpen';
import styles from '../parts/parts.module.css';
import { Answered } from '../parts/Shared';
import shelf from '../parts/shelf.module.css';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'Shelves';

/** One slot: its number, what holds it, and the OSDs on its drive. */
function SlotTile({ slot }: { readonly slot: ShelfSlot }) {
  const state = slotState(slot);
  const lead = slot.osds[0];
  return (
    <li className={shelf.slot} data-state={slot.state} data-role={state.role} title={slot.reason ?? slot.use_reason}>
      <span className={shelf.slotName}>{slotName(slot)}</span>
      <Status role={state.role}>{state.label}</Status>
      {slot.osds.length === 0 ? (
        <span className={shelf.slotText}>{slot.drive?.model ?? (slot.state === 'empty' ? 'No drive' : '')}</span>
      ) : (
        <span className={shelf.slotOSDs}>
          {slot.osds.map((osd) => (
            <Link key={`${osd.id}-${osd.role}`} to={osdLink(osd.id)}>{`osd.${osd.id}${osd.role === 'data' ? '' : ` ${ROLE_WORDS[osd.role]}`}`}</Link>
          ))}
        </span>
      )}
      {lead === undefined ? null : <span className={shelf.slotText}>{[lead.class, lead.utilization === undefined ? undefined : `${formatPercent(lead.utilization)} used`].filter((part) => part !== undefined).join(' · ')}</span>}
    </li>
  );
}

/** The slots of a shelf that are not known, or whose drive's use is not, each with why. */
function Doubts({ slots }: { readonly slots: readonly ShelfSlot[] }) {
  const doubtful = slots.filter((slot) => slot.state === 'unknown' || slot.use === 'unknown' || slot.state === 'no_os_device');
  if (doubtful.length === 0) return null;
  return (
    <ul className={styles.evidence} aria-label="Slots that are not known">
      {doubtful.map((slot) => (
        <li key={slot.id}>{`${slotName(slot)}: ${slot.reason ?? slot.use_reason ?? ''}`}</li>
      ))}
    </ul>
  );
}

function ShelfCard({ item, openPage }: { readonly item: Shelf; readonly openPage: CustomPageContextV1['openPage'] }) {
  const meta = [item.hosts.length > 1 ? `Shared by ${item.hosts.join(' and ')}` : `In ${item.hosts[0] ?? 'no host'}`, counted(item.slots.length, 'slot'), counted(item.osds.length, 'OSD')].join(' · ');
  return (
    <SectionCard
      title={item.name}
      meta={meta}
      actions={
        <Button
          size="row"
          variant="ghost"
          {...(item.osds.length === 0 ? { disabledReason: 'No known OSD has a device in this shelf.' } : {})}
          onClick={() => openPage?.(simulateLink({ shelves: [item.id], mode: 'permanent' }))}
        >
          Simulate the loss of this shelf
        </Button>
      }
      pad
    >
      <Stack gap={8}>
        {item.notes.map((note) => (
          <Notice key={note} tone="info">{note}</Notice>
        ))}
        {item.unplaced.length === 0 ? null : (
          <Notice tone="warning">{`The devices of ${item.unplaced.map((id) => `osd.${id}`).join(', ')} on the hosts of this shelf are not all known: they may be in it, and a slot can then be used by an OSD that is not shown.`}</Notice>
        )}
        {item.slots.length === 0 ? (
          <p className={`${styles.prose} ${styles.muted}`}>The hosts list no slot of this shelf.</p>
        ) : (
          <ul className={shelf.grid} aria-label={`Slots of ${item.name}`}>
            {item.slots.map((slot) => (
              <SlotTile key={slot.id} slot={slot} />
            ))}
          </ul>
        )}
        <Doubts slots={item.slots} />
      </Stack>
    </SectionCard>
  );
}

function hostColumns(retry: (host: ShelfHost) => void, busy: string | undefined, openPage: CustomPageContextV1['openPage']): ReadonlyArray<DataTableColumn<ShelfHost>> {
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
    },
    {
      id: 'act', header: '', fit: 'fixed', width: 220, align: 'end',
      cell: (host) =>
        canRetry(host) ? (
          <Button size="row" variant="ghost" busy={busy === host.name} {...(busy === undefined ? {} : { disabledReason: 'The broker of another host is being started.' })} onClick={() => retry(host)}>
            Try again
          </Button>
        ) : host.state === 'read' && host.behind.length > 0 && openPage !== undefined ? (
          <Button size="row" variant="ghost" onClick={() => openPage(simulateLink({ behind: [host.name], mode: 'permanent' }))}>
            Simulate the loss of its disks
          </Button>
        ) : null,
    },
  ];
}

/** OSDs whose devices are not all known, with why. */
function Unplaced({ osds }: { readonly osds: readonly OSDPlace[] }) {
  const open = osds.filter((osd) => !osd.known);
  if (open.length === 0) return null;
  return (
    <SectionCard title="OSDs that are not placed" count={open.length}>
      <ul className={`${styles.evidence} ${styles.pad}`} aria-label="OSDs that are not placed">
        {open.map((osd) => (
          <li key={osd.id}>
            <Link to={osdLink(osd.id)}>{`osd.${osd.id}`}</Link>
            {`${osd.host === undefined ? '' : ` on ${osd.host}`}: ${placeReason(osd) ?? 'not known'}`}
          </li>
        ))}
      </ul>
    </SectionCard>
  );
}

/** A press of Try again for the broker of a host: one request for each press. */
type Press = { readonly host: string; readonly at: number };

/** What the page shows of an answer. Exported for its test. */
export function ShelvesBody({ data, openPage, onRetry, busy, error }: {
  readonly data: Shelves;
  readonly openPage: CustomPageContextV1['openPage'];
  readonly onRetry: (host: ShelfHost) => void;
  readonly busy: string | undefined;
  readonly error: string | undefined;
}) {
  const columns = hostColumns(onRetry, busy, openPage);
  const off = brokerWords(data);
  if (off !== undefined) {
    return <EmptyState icon="server" title={off.title} hint={off.hint} />;
  }
  const read = data.hosts.filter((host) => host.state === 'read').length;
  const stats: StatItem[] = [
    { label: 'Shelves', value: formatCount(data.shelves.length) },
    { label: 'OSDs placed', value: `${data.placed} / ${data.placed + data.unplaced}`, ...(data.unplaced > 0 ? { tone: 'warning' as const } : {}) },
    { label: 'Hosts read', value: `${read} / ${data.hosts.length}`, ...(read < data.hosts.length ? { tone: 'warning' as const } : {}) },
  ];
  return (
    <Stack gap={12}>
      <StatStrip label="Shelves in numbers" items={stats} />
      <p className={`${styles.prose} ${styles.muted}`}>{`${placedLine(data)} The broker reads the kernel's files on each host and sends no command to a drive or an enclosure. A slot number is the number the kernel and the host bus adapter give, which need not be the label printed on the shelf.`}</p>
      {error === undefined ? null : <Notice tone="warning">{`The broker could not be asked to start again: ${error}`}</Notice>}
      {data.actions.length === 0 ? null : (
        <SectionCard title="Next actions" count={data.actions.length} meta="CRUSH and the shelves the disks are in">
          <ActionList label="Next actions for the shelves" actions={data.actions} />
        </SectionCard>
      )}
      {data.shelves.length === 0 ? (
        <EmptyState compact icon="server" title="No shelf is known" hint={read === 0 ? 'No host was read.' : 'The hosts that were read report no enclosure. Drives inside a server without a backplane that reports slots have no shelf.'} />
      ) : (
        data.shelves.map((item) => <ShelfCard key={item.id} item={item} openPage={openPage} />)
      )}
      <SectionCard title="Hosts" count={data.hosts.length}>
        <DataTable label="Hosts that carry OSDs" rows={data.hosts} getRowKey={(host) => host.name} columns={columns} />
      </SectionCard>
      <Unplaced osds={data.osds} />
    </Stack>
  );
}

function ShelvesPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route } = context;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  // A read of the drives again is the same question with a later `since`: what was read before it is not used, and what is read for it is, while the cluster changes.
  const [since, setSince] = useState<number>();
  // Try again lets the broker of a host start again; once it is let, the drives are read again from that press on.
  const [press, setPress] = useState<Press>();
  const retried = useAnswer<{ readonly host: string }>(connection, ACTIONS.shelvesRetry, press);
  const retriedAt = press !== undefined && retried.state === 'ready' ? press.at : 0;
  const after = Math.max(since ?? 0, retriedAt);
  const answer = useAnswer<Shelves>(connection, ACTIONS.shelves, after === 0 ? {} : { since: after });
  const refresh = () => setSince(Date.now());
  const busy = press !== undefined && retried.state === 'loading' ? press.host : undefined;
  const error = press !== undefined && retried.state === 'failed' ? retried.message : undefined;
  let body;
  if (connection.status === 'failed') {
    body = <NotOpen connection={connection} openPage={context.openPage} />;
  } else {
    body = (
      <Answered answer={answer} cluster={cluster} what="The shelves">
        {(data) => <ShelvesBody data={data} openPage={context.openPage} onRetry={(host) => setPress({ host: host.name, at: Date.now() })} busy={busy} error={error} />}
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
          commands={{
            secondary: [
              {
                id: 'refresh', label: 'Read the drives again', icon: 'refresh', onSelect: refresh,
                ...(answer.data?.broker === 'on' ? {} : { disabledReason: 'The broker does not run for this cluster.' }),
              },
            ],
          }}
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
