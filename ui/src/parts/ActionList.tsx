import { Disclosure, Link, Status, type StatusRole } from '@omniviewdev/kit';

import { counted, type NextAction } from '../ceph';
import { subjectLink } from '../links';
import { CommandList } from './CommandList';
import { sentence } from './ReasonList';
import styles from './parts.module.css';

const SEVERITY: Readonly<Record<NextAction['severity'], { readonly label: string; readonly role: Exclude<StatusRole, 'progress'> }>> = {
  error: { label: 'Error', role: 'error' },
  warning: { label: 'Warning', role: 'attention' },
  info: { label: 'Advice', role: 'info' },
};

/** Ceph writes a missing member of a set as the largest signed number. */
const readable = (text: string): string => text.replaceAll('2147483647', 'none');

/** The first evidence that is shown without opening anything. */
const SHOWN = 2;

function Action({ action, open }: { readonly action: NextAction; readonly open: boolean }) {
  const severity = action.muted ? ({ label: 'Muted', role: 'stopped' } as const) : SEVERITY[action.severity];
  const evidence = action.evidence.map(readable);
  const more = [evidence.length > SHOWN ? `${counted(evidence.length - SHOWN, 'more fact')}` : undefined, counted(action.commands.length, 'command')].filter((part) => part !== undefined).join(', ');
  return (
    <li className={styles.action}>
      <div className={styles.actionHead}>
        <span className={styles.actionState}>
          <Status role={severity.role}>{severity.label}</Status>
        </span>
        <h3 className={styles.actionTitle}>{action.title}</h3>
      </div>
      <div className={styles.actionBody}>
        <p className={styles.prose}>{sentence(action.reason)}</p>
        {evidence.length === 0 ? null : (
          <ul className={styles.evidence} aria-label="Evidence">
            {evidence.slice(0, SHOWN).map((line) => (
              <li key={line}>{line}</li>
            ))}
          </ul>
        )}
        <Disclosure title="Links and commands" meta={more} defaultOpen={open}>
          <div className={styles.pad}>
            {evidence.length <= SHOWN ? null : (
              <ul className={styles.evidence} aria-label="More evidence">
                {evidence.slice(SHOWN).map((line) => (
                  <li key={line}>{line}</li>
                ))}
              </ul>
            )}
            {action.subjects.length === 0 ? null : (
              <div className={styles.subjects}>
                {action.subjects.map((subject) => {
                  const { label, to } = subjectLink(subject);
                  return to === undefined ? <span key={subject}>{label}</span> : <Link key={subject} to={to}>{label}</Link>;
                })}
              </div>
            )}
            {action.truncated ? <p className={`${styles.prose} ${styles.muted}`}>The list is cut. The commands show the rest.</p> : null}
            <CommandList commands={action.commands} />
          </div>
        </Disclosure>
      </div>
    </li>
  );
}

/** What to do next, most urgent first, each with why, what shows it and the commands to look further. */
export function ActionList({ actions, label, open = false }: { readonly actions: readonly NextAction[]; readonly label: string; readonly open?: boolean }) {
  return (
    <ol className={styles.actions} aria-label={label}>
      {actions.map((action) => (
        <Action key={action.id} action={action} open={open} />
      ))}
    </ol>
  );
}
