import { IconButton } from '@omniviewdev/kit';
import { useEffect, useState } from 'react';

import styles from './parts.module.css';

/** Copies text and says for a moment that it did, or that the window refused. */
function CopyButton({ text }: { readonly text: string }) {
  const [said, setSaid] = useState<'copied' | 'refused' | undefined>(undefined);
  useEffect(() => {
    if (said === undefined) return undefined;
    const timer = setTimeout(() => setSaid(undefined), 1600);
    return () => clearTimeout(timer);
  }, [said]);
  const copy = () => {
    const done = navigator.clipboard?.writeText(text);
    if (done === undefined) setSaid('refused');
    else done.then(() => setSaid('copied'), () => setSaid('refused'));
  };
  return <IconButton icon={said === 'copied' ? 'check' : 'copy'} size="row" variant="ghost" label={said === 'copied' ? 'Copied' : said === 'refused' ? 'Copy was refused; select the text' : `Copy ${text}`} onClick={copy} />;
}

/** Commands for an administrator to run on a host of the cluster. They are text: nothing here runs them. */
export function CommandList({ commands }: { readonly commands: readonly string[] }) {
  return (
    <ul className={styles.commands} aria-label="Commands to run on a host of the cluster">
      {commands.map((command) => (
        <li key={command} className={styles.command}>
          <code>{command}</code>
          <CopyButton text={command} />
        </li>
      ))}
    </ul>
  );
}
