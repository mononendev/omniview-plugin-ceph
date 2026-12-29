import { DataTable, Link, Status, type DataTableColumn } from '@omniviewdev/kit';

import type { BehindDrive, ShelfController, ShelfDrive } from '../ceph';
import { osdLink } from '../links';
import { stayWords } from '../model/pull';
import { ROLE_WORDS, serialWords } from '../model/shelves';
import styles from './parts.module.css';

/** What the drive of a row holds, in words. */
const usageWords = (row: BehindDrive): string => (row.use === 'none' ? 'Not used by Ceph' : row.use === 'unknown' ? (row.use_reason ?? 'Not known') : '');

function columns(drives: ReadonlyMap<string, ShelfDrive>, sensitive: boolean): ReadonlyArray<DataTableColumn<BehindDrive>> {
  return [
    { id: 'device', header: 'Device', fit: 'fixed', width: 110, cell: (row) => row.device ?? '', sortKey: (row) => row.device ?? '', text: (row) => row.device ?? '' },
    { id: 'drive', header: 'Drive', fit: 'flex', cell: (row) => [drives.get(row.drive)?.model ?? 'Model not reported', serialWords(drives.get(row.drive), sensitive)].join(', ') },
    { id: 'slot', header: 'Slot', fit: 'fixed', width: 110, cell: () => <Status role="info">Not known</Status> },
    {
      id: 'osds', header: 'OSDs', fit: 'flex',
      cell: (row) =>
        row.osds.length === 0 ? (
          usageWords(row)
        ) : (
          <span className={styles.subjects}>
            {row.osds.map((osd) => (
              <span key={`${osd.id}-${osd.role}`}>
                <Link to={osdLink(osd.id)}>{`osd.${osd.id}`}</Link>
                {` ${ROLE_WORDS[osd.role]}: ${osd.up ? 'up' : 'down'}, ${osd.in ? 'in' : 'out'}`}
              </span>
            ))}
          </span>
        ),
    },
    {
      id: 'pull', header: 'When pulled', fit: 'flex',
      cell: (row) => stayWords(row.pull) ?? '',
    },
  ];
}

/** The drives behind the RAID controller of a shelf that lists no slot: each with its OSDs, and no slot, which no host knows. */
export function BehindDrives({ controller, drives, sensitive }: { readonly controller: ShelfController; readonly drives: ReadonlyMap<string, ShelfDrive>; readonly sensitive: boolean }) {
  return <DataTable label={`Drives behind the same RAID controller (${controller.driver}), slot not known`} rows={controller.drives ?? []} getRowKey={(row) => row.drive} columns={columns(drives, sensitive)} />;
}
