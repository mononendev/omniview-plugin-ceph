import { Button, Link, Status } from '@omniviewdev/kit';
import { useMemo, useState } from 'react';

import { type ShelfLook } from '../ceph';
import { osdLink } from '../links';
import { mustStay } from '../model/pull';
import { foldLooks, lookTold, serialWords } from '../model/shelves';
import styles from './parts.module.css';
import { AskCeph, PullVerdict } from './PullVerdict';
import shelf from './shelf.module.css';

const FIRST = 8;

/** The disks that a person may have to pull, most urgent first: the slot, the drive that must be in it, and whom it hits besides. */
export function LookList({ looks, more, sensitive, aged, flags, onShow }: { readonly looks: readonly ShelfLook[]; readonly more: number; readonly sensitive: boolean; readonly aged: boolean; readonly flags: readonly string[]; readonly onShow: (shelf: string, slot: string) => void }) {
  const [every, setEvery] = useState(false);
  const { listed, folded } = useMemo(() => foldLooks(looks), [looks]);
  const shown = every ? listed : listed.slice(0, FIRST);
  // A disk that failed can be both: an OSD that has lost its drive, and a slot whose drive no host sees.
  const both = looks.some((look) => look.why === 'not_presented') && looks.some((look) => look.why === 'down' && look.slot === undefined);
  return (
    <>
      <ul className={styles.actions} aria-label="Disks to look at">
        {shown.map((look) => {
          const told = lookTold(look);
          const { shelf: shelfID, slot } = look;
          const own = folded.get(look.id) ?? [];
          const facts = { aged, flags, osds: look.osds };
          const keep = mustStay(look.pull);
          return (
            <li key={look.id} className={styles.action}>
              {keep ? <PullVerdict pull={look.pull} facts={facts} /> : null}
              <div className={styles.actionHead}>
                <span className={styles.actionState}>
                  <Status role={told.state.role}>{told.state.label}</Status>
                </span>
                <span className={shelf.where}>
                  <h3 className={styles.actionTitle}>{told.where}</h3>
                  {shelfID === undefined || slot === undefined ? null : <Button size="row" variant="ghost" onClick={() => onShow(shelfID, slot)}>Show the slot</Button>}
                </span>
              </div>
              <div className={styles.actionBody}>
                <span className={shelf.drive}>
                  {told.what === undefined ? null : <span>{told.what}</span>}
                  {told.named.map((id) => <Link key={id} to={osdLink(id)}>{`osd.${id}`}</Link>)}
                  {look.host === undefined ? null : <span>{`on ${look.host}`}</span>}
                  {look.model === undefined ? null : <span>{look.model}</span>}
                  {look.slot === undefined || look.why === 'not_presented' ? null : <span>Serial number: {look.serial === undefined ? serialWords(look, sensitive) : <span className={shelf.mono}>{look.serial}</span>}</span>}
                </span>
                {told.also === undefined ? null : <Status role="attention">{told.also}</Status>}
                {own.length === 0 ? null : (
                  <span className={styles.subjects}>
                    <span>Their own disks:</span>
                    {own.map((disk) => <span key={disk.id}>{lookTold(disk).place}</span>)}
                  </span>
                )}
                {look.reason === undefined || look.reason === '' || (look.why === 'db_down' && look.slot !== undefined) ? null : <p className={`${styles.prose} ${styles.muted}`}>{look.reason}</p>}
                {keep ? null : <PullVerdict pull={look.pull} facts={facts} />}
                <AskCeph pull={look.pull} facts={facts} />
              </div>
            </li>
          );
        })}
      </ul>
      <div className={styles.pad}>
        {listed.length > FIRST ? <span><Button size="row" variant="ghost" onClick={() => setEvery((now) => !now)} aria-expanded={every}>{every ? 'Show fewer' : `Show ${listed.length - FIRST} more`}</Button></span> : null}
        {more > 0 ? <p className={styles.prose}>{`${more} more are not listed.`}</p> : null}
        {both ? <p className={styles.prose}>An OSD whose slot is not known and a drive that no host sees can be the same disk. Nothing proves it: look at the lamps of the shelf.</p> : null}
        {sensitive ? null : (
          <p className={styles.prose}>Serial numbers and the ids of shelves are hidden, so the end of a shelf&apos;s name here is not printed on the shelf. With sensitive: true in the cluster file they are shown.</p>
        )}
        <p className={`${styles.prose} ${styles.muted}`}>
          An OSD that is down or out does not prove that its disk has failed. Compare the serial number on the drive before you pull it: a slot number is the one the host gives, which need not be the label printed on the shelf.
        </p>
      </div>
    </>
  );
}
