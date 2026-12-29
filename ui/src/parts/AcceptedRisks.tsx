import { Button, Notice, Stack, Status, Text } from '@omniviewdev/kit';
import { useState } from 'react';

import { counted, timeWords, type AcceptedRisk } from '../ceph';
import styles from './parts.module.css';

type AcceptedRisksProps = {
  readonly accepted: readonly AcceptedRisk[];
  /** Why the file of the accepted risks accepts nothing, and where it is. */
  readonly problem: string | undefined;
  readonly file: string | undefined;
  /** Runs a command on an acceptance; answers why it failed, or nothing. */
  readonly run: (command: 'stop' | 'confirm', key: string) => Promise<string | undefined>;
};

/** One quiet line for the risks that a person accepted, and what each is when it is opened. New pools under a wide acceptance are told on the line until they are confirmed. */
export function AcceptedRisks({ accepted, problem, file, run }: AcceptedRisksProps) {
  const [open, setOpen] = useState(false);
  const [error, setError] = useState<string>();
  const [busy, setBusy] = useState<string>();
  const start = (command: 'stop' | 'confirm', key: string) => {
    setBusy(key);
    setError(undefined);
    void run(command, key).then((failed) => {
      setBusy(undefined);
      setError(failed);
    });
  };
  const hidden = accepted.reduce((sum, item) => sum + item.hides.length, 0);
  const fresh = [...new Set(accepted.flatMap((item) => item.new_pools))];
  return (
    <>
      {problem === undefined ? null : (
        <Notice tone="warning" title="The accepted risks could not be read">
          {`${problem} Nothing is accepted until it is fixed.${file === undefined ? '' : ` File: ${file}`}`}
        </Notice>
      )}
      {accepted.length === 0 ? null : (
        <div className={styles.pad}>
          <Stack gap={8}>
            <div className={styles.subjects}>
              <Text tone="muted">{hidden === 0 ? `${counted(accepted.length, 'acceptance')}, nothing hidden now` : `${counted(hidden, 'accepted risk')}`}</Text>
              {fresh.length === 0 ? null : <Status role="info">{`New since you accepted: ${counted(fresh.length, 'pool')} (${fresh.slice(0, 3).join(', ')}${fresh.length > 3 ? ', …' : ''})`}</Status>}
              <Button size="row" variant="ghost" aria-expanded={open} onClick={() => setOpen((now) => !now)}>
                {open ? 'Hide' : 'Show'}
              </Button>
            </div>
            {error === undefined ? null : <Notice tone="error" live="alert">{error}</Notice>}
            {!open ? null : (
              <ul className={styles.evidence} aria-label="Accepted risks">
                {accepted.map((item) => (
                  <li key={item.key}>
                    <p className={styles.prose}>{item.sentence}</p>
                    <p className={`${styles.prose} ${styles.muted}`}>{`Accepted ${timeWords(item.at) ?? item.at}. ${item.hides.length === 0 ? 'It hides nothing now.' : `Hidden: ${item.hides.join('; ')}.`}`}</p>
                    {item.note === undefined || item.note === '' ? null : <p className={`${styles.prose} ${styles.muted}`}>{`Note: ${item.note}`}</p>}
                    <Button size="row" variant="ghost" {...(busy === undefined ? {} : { disabledReason: 'The last command is still running.' })} onClick={() => start('stop', item.key)}>
                      Stop accepting
                    </Button>
                    {item.new_pools.length === 0 ? null : (
                      <Button size="row" variant="ghost" {...(busy === undefined ? {} : { disabledReason: 'The last command is still running.' })} onClick={() => start('confirm', item.key)}>
                        {`Accept the new pools too (${item.new_pools.join(', ')})`}
                      </Button>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </Stack>
        </div>
      )}
    </>
  );
}
