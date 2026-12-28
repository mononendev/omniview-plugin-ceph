import { Button, Checkbox, Link, Status } from '@omniviewdev/kit';
import { useMemo, useState } from 'react';

import { counted, type ShelfLook } from '../ceph';
import { osdLink } from '../links';
import { askCeph, mustStay } from '../model/pull';
import { foldLooks, lookTold, namesOf, serialWords } from '../model/shelves';
import { CommandList } from './CommandList';
import styles from './parts.module.css';
import { AskCeph, PullVerdict } from './PullVerdict';
import shelf from './shelf.module.css';

const FIRST = 8;

/** One disk of the list, by its slot and its OSDs: the ids of entries can change with each answer. */
const diskOf = (look: ShelfLook): string => `${look.slot ?? ''} ${(look.pull?.osds ?? []).join(',')}`;

/** Whether OSDs that are not known may be on the disk too. */
const maybeMore = (look: ShelfLook): boolean => look.pull?.verdict === 'unknown' || (look.pull?.assumed ?? []).length > 0;

/** The disks that a person may have to pull, most urgent first: the slot, the drive that must be in it, and whom it hits besides. */
export function LookList({ looks, more, sensitive, aged, flags, onTogether, onShow }: { readonly looks: readonly ShelfLook[]; readonly more: number; readonly sensitive: boolean; readonly aged: boolean; readonly flags: readonly string[]; readonly onTogether: ((osds: readonly number[]) => void) | undefined; readonly onShow: (shelf: string, slot: string) => void }) {
  const [every, setEvery] = useState(false);
  const { listed, folded } = useMemo(() => foldLooks(looks), [looks]);
  const [marked, setMarked] = useState<ReadonlySet<string>>(new Set());
  // Only what is still in the list counts.
  const chosen = listed.filter((look) => marked.has(diskOf(look)));
  const osds = [...new Set(chosen.flatMap((look) => look.pull?.osds ?? []))].sort((a, b) => a - b);
  const stay = chosen.filter((look) => mustStay(look.pull)).length;
  const mark = (look: ShelfLook) =>
    setMarked((now) => {
      const next = new Set(now);
      if (!next.delete(diskOf(look))) next.add(diskOf(look));
      return next;
    });
  const shown = every ? listed : listed.slice(0, FIRST);
  // A disk that failed can be both: an OSD that has lost its drive, and a slot whose drive no host sees.
  const both = looks.some((look) => look.why === 'not_presented') && looks.some((look) => look.why === 'down' && look.slot === undefined);
  return (
    <>
      {onTogether === undefined ? null : (
        <div className={shelf.together}>
          <span className={styles.prose}>
            {chosen.length === 0 ? 'Every verdict is for one disk alone. To pull more than one, choose them first.' : `${counted(chosen.length, 'disk')} chosen, with ${namesOf(osds, 8)}.${chosen.some(maybeMore) ? ' Other OSDs may be on them too: the result leaves those out.' : ''}${stay === 0 ? '' : ` ${stay === 1 ? 'One of them' : `${stay} of them`} must not be pulled even alone: see below.`}`}
          </span>
          <Button size="row" {...(chosen.length < 2 ? { disabledReason: 'Choose two or more disks in the list.' } : {})} onClick={() => onTogether(osds)}>What if I pull these together</Button>
          {chosen.length < 2 ? null : (
            <span className={shelf.ask}>
              <span className={styles.muted}>To check them together with Ceph:</span>
              <CommandList commands={askCeph({ verdict: 'unknown', osds })} />
            </span>
          )}
        </div>
      )}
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
                  <span className={shelf.choose} role="group" aria-label={told.where}>
                    {onTogether === undefined ? null : <Checkbox label="Choose" checked={marked.has(diskOf(look))} onCheckedChange={() => mark(look)} {...((look.pull?.osds ?? []).length === 0 ? { disabledReason: 'No OSD is known on this disk, so nothing can be computed for it.' } : {})} />}
                    {shelfID === undefined || slot === undefined ? null : <Button size="row" variant="ghost" onClick={() => onShow(shelfID, slot)}>Show the slot</Button>}
                  </span>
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
