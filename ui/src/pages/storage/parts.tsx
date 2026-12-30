import { Button, EmptyState, Notice, PageHeader, ViewFrame, type IconName, type PageHeaderFact } from '@omniviewdev/kit';
import { useEffect, type ReactNode } from 'react';

import { timeWords } from '../../ceph';
import type { CephConnection } from '../../data/connection';
import type { Answer } from '../../data/useAnswer';
import { useStoragePage, type Paged, type STORAGE_ACTIONS } from '../../data/useStorage';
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

/**
 * Why a read of the explorer failed. The plugin's own words come first (`read-failure`, through `useAnswer`): they name the part, the cephx user or the program. The words for a code alone are about the storage commands, never
 * about the OSD map, which these reads do not need.
 */
export function storageFailureWords(answer: Pick<Answer<unknown>, 'code' | 'message' | 'reason'>, notFound: string): string {
  if (answer.code === 'NOT_FOUND') return notFound;
  if (answer.reason !== undefined) return answer.reason;
  switch (answer.code) {
    case 'FORBIDDEN':
    case 'UNAUTHORIZED':
      return 'Ceph refused the cephx user that the plugin reads this with.';
    case 'UNAVAILABLE':
      return 'The storage commands gave no answer in time: the plugin runs at most 30 of them a minute on a connection. Ask again in a few seconds.';
    case 'TIMEOUT':
      return 'The answer took too long. Ask again in a few seconds.';
    case 'UNSUPPORTED':
      return 'The plugin cannot read this on this connection: the program is missing, or this Ceph release does not offer the command.';
    case 'RESOURCE_LIMIT':
      return 'The answer is larger than a page can hold.';
    default:
      return answer.message ?? 'It could not be read.';
  }
}

/** The answer of a read of the explorer, or what stands in its place while there is none. A failure beside an earlier answer keeps that answer, under a line that says so. */
export function StorageAnswered<T>({ answer, what, notFound, children }: { readonly answer: Answer<T>; readonly what: string; readonly notFound: string; readonly children: (data: T) => ReactNode }) {
  if (answer.data === undefined) {
    if (answer.state === 'failed') return <EmptyState compact icon="octagon-x" title={`${what} could not be read`} hint={storageFailureWords(answer, notFound)} action={{ label: 'Retry', onSelect: answer.retry }} />;
    return answer.state === 'idle' ? null : <EmptyState compact icon="loader" title={`Reading ${what.charAt(0).toLowerCase()}${what.slice(1)}`} />;
  }
  return (
    <>
      {answer.state === 'failed' ? <Notice tone="warning">{`This is the last answer. ${storageFailureWords(answer, 'It could not be read again.')}`}</Notice> : null}
      {children(answer.data)}
    </>
  );
}

/** One page of a list after the first: it reads its own answer and hands it up, and says when it fails. */
export function MorePage<T extends Paged>({ connection, action, params, cursor, onPage, what }: {
  readonly connection: CephConnection;
  readonly action: typeof STORAGE_ACTIONS.images | typeof STORAGE_ACTIONS.buckets;
  readonly params: Readonly<Record<string, unknown>>;
  readonly cursor: string;
  readonly onPage: (cursor: string, list: T) => void;
  readonly what: string;
}) {
  const answer = useStoragePage<T>(connection, action, { ...params, cursor });
  const { data } = answer;
  useEffect(() => {
    if (data !== undefined) onPage(cursor, data);
  }, [data, cursor, onPage]);
  if (answer.state !== 'failed') return null;
  return <Notice tone="warning" title={`The next ${what} could not be read`}>{storageFailureWords(answer, 'They do not exist any more.')}</Notice>;
}

/**
 * Says that a part of the page is still being read: the page asks again by itself, or, when `stopped` is set, it gave up
 * asking (nothing new came in, or it asked for long), and offers to read again, which starts the asks over.
 */
export function StillReading({ text, stopped }: { readonly text: string; readonly stopped: (() => void) | undefined }) {
  if (stopped === undefined) return <Notice tone="info">{`${text} This page asks again by itself.`}</Notice>;
  return (
    <Notice tone="warning" actions={<Button size="row" onClick={stopped}>Read again</Button>}>
      {`${text} This page stopped asking: nothing new came in after several asks, or it asked for ten minutes.`}
    </Notice>
  );
}

/** When the list was read: what the plugin keeps is served for a minute, so the list can be older than the page. */
export const readWords = (at: string): string => {
  const words = timeWords(at);
  return words === undefined ? '' : `. Read ${words}`;
};
