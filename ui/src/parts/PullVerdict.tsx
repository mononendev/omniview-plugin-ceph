import { Notice, Status } from '@omniviewdev/kit';

import type { Pull } from '../ceph';
import { ALONE, askCeph, askWords, pullTold, type PullFacts } from '../model/pull';
import { CommandList } from './CommandList';
import styles from './parts.module.css';
import shelf from './shelf.module.css';

export type PullVerdictProps = { readonly pull: Pull | undefined; readonly facts: PullFacts };

/** What a pull of a disk does to the data. "Do not pull" is a box of its own, so that nobody reads past it. */
export function PullVerdict({ pull, facts }: PullVerdictProps) {
  const told = pullTold(pull, facts);
  if (told.keep) return <Notice tone="error" title={told.title}>{told.text}</Notice>;
  return (
    <div>
      <Status role={told.state.role}>{told.title}</Status>
      <p className={`${styles.prose} ${styles.muted}`}>{told.text}</p>
      {told.alone ? <p className={`${styles.prose} ${shelf.alone}`}>{ALONE}</p> : null}
    </div>
  );
}

/** Commands for the person: how the data is repaired, and Ceph's own answer to the same question. */
export function AskCeph({ pull, facts }: PullVerdictProps) {
  const commands = askCeph(pull);
  const repair = pull?.repair ?? [];
  return (
    <>
      {repair.length === 0 ? null : (
        <div className={shelf.ask}>
          <span className={styles.muted}>To let Ceph repair the copies that differ:</span>
          <CommandList commands={repair} />
        </div>
      )}
      {commands.length === 0 ? null : (
        <div className={shelf.ask}>
          <span className={styles.muted}>{askWords(pullTold(pull, facts))}</span>
          <CommandList commands={commands} />
        </div>
      )}
    </>
  );
}
