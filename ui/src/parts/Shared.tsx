import { EmptyState, KeyValue, Notice, Status, type KeyValueRow } from '@omniviewdev/kit';
import type { ReactNode } from 'react';

import { formatCount, type AnswerData, type ClusterBody, type PlacementCheck } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { ageOf, isSettled, isWaiting, MISMATCH, partOf } from '../model/freshness';
import { doubtWords } from '../model/protection';
import { Aged } from './Banner';

/** What a failed answer means, in the plugin's words: the host does not repeat the words of a backend. */
export function answerWords(answer: Pick<Answer<unknown>, 'code' | 'message' | 'reason'>, notFound: string): string {
  if (answer.reason !== undefined && answer.code !== 'NOT_FOUND') return answer.reason;
  switch (answer.code) {
    case 'NOT_FOUND':
      return notFound;
    case 'FORBIDDEN':
    case 'UNAUTHORIZED':
      return 'Access to what this is computed from is denied.';
    case 'UNAVAILABLE':
      return 'The OSD map and the CRUSH map of this cluster are not loaded, so it cannot be computed.';
    case 'UNSUPPORTED':
      return 'It cannot be computed for this pool, or this cluster does not offer what it needs.';
    case 'CONFLICT':
      return MISMATCH.text;
    case 'RESOURCE_LIMIT':
      return 'The answer is larger than a page can hold.';
    default:
      return answer.message ?? 'It could not be computed.';
  }
}

/** The answer of an action, or what stands in its place while there is none. An answer that is no longer renewed, or that is computed from old data, stays, under a line that says so. An answer that is only being renewed has no line here: it would push the content down with every change of the OSD map. A caller that says the age itself sets `aged` to false. */
export function Answered<T extends { readonly data?: AnswerData }>({ answer, what, cluster, notFound, aged = true, children }: { readonly answer: Answer<T>; readonly what: string; readonly cluster: ClusterBody | undefined; readonly aged?: boolean; readonly notFound?: string; readonly children: (data: T) => ReactNode }) {
  if (answer.data === undefined) {
    if (answer.code === 'UNAVAILABLE' && isWaiting(partOf(cluster, 'osdmap'))) return <EmptyState compact icon="loader" title="The cluster is still being read" />;
    if (answer.state === 'failed') return <EmptyState compact icon="octagon-x" title={`${what} could not be read`} hint={answerWords(answer, notFound ?? 'This cluster does not have it.')} action={{ label: 'Retry', onSelect: answer.retry }} />;
    return answer.state === 'idle' ? null : <EmptyState compact icon="loader" title={`Computing ${what.charAt(0).toLowerCase()}${what.slice(1)}`} />;
  }
  return (
    <>
      {answer.state === 'failed' ? <Notice tone="warning">{`This is the last answer. ${answerWords(answer, 'It could not be renewed.')}`}</Notice> : null}
      {aged && !isSettled(ageOf(answer.data.data, cluster)) ? <Aged data={answer.data.data} cluster={cluster} /> : null}
      {children(answer.data)}
    </>
  );
}

/** How far the computed placement can be trusted, on which every prediction rests: a quiet line when the cluster confirms it, a warning when it does not. */
export function Trust({ check, data, cluster }: { readonly check: PlacementCheck; readonly data: AnswerData | undefined; readonly cluster: ClusterBody | undefined }) {
  // The age of the data is why nothing confirms it: that is said once, and without alarm while the data is only being renewed.
  const age = ageOf(data, cluster)?.kind;
  if (age === 'old' || age === 'updating') return <Aged data={data} cluster={cluster} />;
  const words = doubtWords(check.reliability, check.reason);
  return words === undefined ? (
    <Status role="healthy">{`Placement verified for all ${formatCount(check.compared)} placement groups`}</Status>
  ) : (
    <Notice tone="warning" title="This prediction can be wrong">{`${words}.`}</Notice>
  );
}

/** Name and value pairs whose absent values are left to the kit's dash. */
export const Pairs = ({ rows }: { readonly rows: readonly KeyValueRow[] }) => <KeyValue labelWidth={130} rows={rows} />;
