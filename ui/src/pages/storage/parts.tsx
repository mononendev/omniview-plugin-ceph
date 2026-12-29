import { EmptyState, Notice, PageHeader, ViewFrame, type IconName, type PageHeaderFact } from '@omniviewdev/kit';
import type { ReactNode } from 'react';

import type { Trouble } from '../../model/freshness';
import { Banner } from '../../parts/Banner';
import styles from '../../parts/parts.module.css';
import { PLUGIN_NAME, TILE } from '../../plugin';
import local from './storage.module.css';
import type { Told } from './words';

/** Lines of the cluster file, as text to select and copy. */
export function Snippet({ lines, label }: { readonly lines: readonly string[]; readonly label: string }) {
  return (
    <pre className={local.snippet} aria-label={label}>
      {lines.join('\n')}
    </pre>
  );
}

/** A part that has no rows to show: its words are the page. A quiet state (none, reading) is told in one quiet line; the others have an icon of their own. */
export function ToldView({ words }: { readonly words: Told }) {
  return (
    <div className={local.told}>
      <EmptyState compact icon={words.icon} title={words.title} hint={words.hint} />
      {words.lines === undefined ? null : <Snippet lines={words.lines} label="Lines to add to the cluster file" />}
    </div>
  );
}

/** A part that is not whole, beside rows that are shown: what is missing, above them. */
export function NoteView({ words }: { readonly words: Told }) {
  return <Notice tone={words.tone === 'error' ? 'error' : 'warning'} title={words.title}>{words.hint}</Notice>;
}

/** The frame of every page of the explorer: the header, with the place for later actions, and the body under the banner of a cluster that is not whole. */
export function StorageFrame({ label, title, subtitle, icon, facts, refresh, trouble, children }: {
  readonly label: string;
  readonly title: string;
  readonly subtitle: string | undefined;
  readonly icon: IconName;
  readonly facts?: readonly PageHeaderFact[];
  /** Reads again. Absent while there is nothing to read again. */
  readonly refresh: { readonly onSelect: () => void; readonly disabledReason?: string } | undefined;
  readonly trouble: Trouble | undefined;
  readonly children: ReactNode;
}) {
  return (
    <ViewFrame
      label={label}
      header={
        <PageHeader
          title={title}
          subtitle={subtitle ?? PLUGIN_NAME}
          tile={{ icon, tone: TILE.tone }}
          {...(facts === undefined ? {} : { facts })}
          {...(refresh === undefined ? {} : { commands: { secondary: [{ id: 'refresh', label: 'Read again', icon: 'refresh', ...refresh }] } })}
        />
      }
    >
      <div className={styles.container}>
        {trouble === undefined ? null : <Banner trouble={trouble} />}
        {children}
      </div>
    </ViewFrame>
  );
}
