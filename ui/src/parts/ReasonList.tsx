import { Status, type StatusRole } from '@omniviewdev/kit';

import { unknownWords, type Age } from '../model/freshness';
import styles from './parts.module.css';

export type ReasonItem = {
  readonly id: string;
  readonly state: { readonly label: string; readonly role: Exclude<StatusRole, 'progress'> };
  readonly title: string;
  readonly text?: string;
  readonly evidence: readonly string[];
};

/** A sentence of the backend as a line of its own: with a capital letter, unless it starts with the name of an OSD, and a full stop. */
export function sentence(text: string): string {
  const start = /^osd\.\d/.test(text) ? text : `${text.charAt(0).toUpperCase()}${text.slice(1)}`;
  return /[.!?]$/.test(start) ? start : `${start}.`;
}

/** That nothing is wrong, as far as the age of the data lets it be said: good for current data, the same without the good mark while it is being renewed, and `unknown` for data that is old or not complete. */
export const nothingWrong = (age: Age | undefined, well: ReasonItem, unknown: ReasonItem): ReasonItem => (age === undefined ? well : age.kind === 'updating' ? { ...well, state: { label: 'Updating', role: 'info' } } : unknown);

/** What cannot be said, because what it rests on was not read. It stands beside the reasons that were found, and in the place of a good verdict. */
export const notKnown = (unknown: readonly string[], text?: string): ReasonItem => ({ id: 'not-known', state: { label: 'Not known', role: 'info' }, title: 'Not everything that this rests on was read', text: `${text === undefined ? '' : `${text} `}${unknownWords(unknown)}`, evidence: [] });

/** What is wrong or notable, each with its state, why it is so and what shows it. Nothing is cut: the reason is what the list is for. */
export function ReasonList({ label, items }: { readonly label: string; readonly items: readonly ReasonItem[] }) {
  return (
    <ul className={styles.actions} aria-label={label}>
      {items.map((item) => (
        <li key={item.id} className={styles.action}>
          <div className={styles.actionHead}>
            <span className={styles.actionState}>
              <Status role={item.state.role}>{item.state.label}</Status>
            </span>
            <h3 className={styles.actionTitle}>{item.title}</h3>
          </div>
          {item.text === undefined && item.evidence.length === 0 ? null : (
            <div className={styles.actionBody}>
              {item.text === undefined ? null : <p className={styles.prose}>{item.text}</p>}
              {item.evidence.length === 0 ? null : (
                <ul className={styles.evidence}>
                  {item.evidence.map((line) => (
                    <li key={line}>{line}</li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </li>
      ))}
    </ul>
  );
}
