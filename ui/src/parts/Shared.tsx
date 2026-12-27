import { EmptyState, KeyValue, Notice, Status, type KeyValueRow } from '@omniviewdev/kit';
import type { ReactNode } from 'react';

import { formatCount, type PlacementCheck } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { doubtWords } from '../model/protection';

/** What a failed answer means, in the plugin's words: the host does not repeat the words of a backend. */
export function answerWords(answer: Pick<Answer<unknown>, 'code' | 'message'>, notFound: string): string {
  switch (answer.code) {
    case 'NOT_FOUND':
      return notFound;
    case 'FORBIDDEN':
    case 'UNAUTHORIZED':
      return 'Access to this answer is denied.';
    case 'UNAVAILABLE':
      return 'The OSD map and the CRUSH map of this cluster are not loaded, so it cannot be computed.';
    case 'RESOURCE_LIMIT':
      return 'The answer is larger than a page can hold.';
    default:
      return answer.message ?? 'It could not be computed.';
  }
}

/** The answer of an action, or what stands in its place while there is none. An answer that is no longer renewed stays, under a line that says so. */
export function Answered<T>({ answer, what, notFound, children }: { readonly answer: Answer<T>; readonly what: string; readonly notFound?: string; readonly children: (data: T) => ReactNode }) {
  if (answer.data === undefined) {
    if (answer.state === 'failed') return <EmptyState compact icon="octagon-x" title={`${what} could not be read`} hint={answerWords(answer, notFound ?? 'This cluster does not have it.')} action={{ label: 'Retry', onSelect: answer.retry }} />;
    return answer.state === 'idle' ? null : <EmptyState compact icon="loader" title={`Computing ${what.charAt(0).toLowerCase()}${what.slice(1)}`} />;
  }
  return (
    <>
      {answer.state === 'failed' ? <Notice tone="warning">{`This is the last answer. ${answerWords(answer, 'It could not be renewed.')}`}</Notice> : null}
      {children(answer.data)}
    </>
  );
}

/** How far the computed placement can be trusted, on which every prediction rests: a quiet line when the cluster confirms it, a warning when it does not. */
export function Trust({ check }: { readonly check: PlacementCheck }) {
  const words = doubtWords(check.reliability, check.reason);
  return words === undefined ? (
    <Status role="healthy">{`Placement verified for all ${formatCount(check.compared)} placement groups`}</Status>
  ) : (
    <Notice tone="warning" title="This prediction can be wrong">{`${words}.`}</Notice>
  );
}

/** Name and value pairs whose absent values are left to the kit's dash. */
export const Pairs = ({ rows }: { readonly rows: readonly KeyValueRow[] }) => <KeyValue labelWidth={130} rows={rows} />;
