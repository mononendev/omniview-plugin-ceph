import { Button, ListRows, Notice, SectionCard, Select, Stack, TextInput } from '@omniviewdev/kit';
import { jsonToValue, runAction, valueToJSON, type ActionOutcome, type ResourceReference } from '@omniviewdev/runtime/ui/v2';
import { useState } from 'react';

import type { ClusterBody } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useAnswer } from '../data/useAnswer';
import { PROVIDER } from '../ids';
import styles from './parts.module.css';

// The guarded changes of a cluster (`pkg/plugin/changes.go`): only on a connection whose entry says `changes: true`, which the cluster record says. A press asks the backend for the dry run
// (`plan_change`, a read), shows it, and only the button of this review runs the change, with the revision of that dry run: the backend refuses a run when the cluster changed since.

export const FLAGS = ['noout', 'norebalance', 'nobackfill', 'norecover', 'noscrub', 'nodeep-scrub'] as const;

export type ChangeAction = 'set-flag' | 'unset-flag' | 'out-osds' | 'in-osds' | 'remove-upmap-leftovers';

export type ChangeInput = { readonly flag?: string; readonly osds?: readonly number[] };

/** The dry run as the backend answers it. */
export type ChangePlan = {
  readonly action: string;
  readonly revision?: string;
  readonly warnings: readonly string[];
  readonly blockers: readonly string[];
  readonly changes: readonly string[];
};

/** What came of a run, in the words a person reads. */
export type ChangeResult = { readonly tone: 'success' | 'warning' | 'error' | 'info'; readonly title: string; readonly text: string; readonly undo?: { readonly action: ChangeAction; readonly input: ChangeInput; readonly text?: string } };

const words = (value: unknown): readonly string[] => (Array.isArray(value) ? value.filter((line): line is string => typeof line === 'string') : []);

export function planOf(answer: unknown): ChangePlan | undefined {
  if (typeof answer !== 'object' || answer === null) return undefined;
  const a = answer as Record<string, unknown>;
  if (typeof a.action !== 'string') return undefined;
  return { action: a.action, revision: typeof a.revision === 'string' && a.revision !== '' ? a.revision : undefined, warnings: words(a.warnings), blockers: words(a.blockers), changes: words(a.changes) };
}

/** The ids of an out or in, from what a person typed: `3`, `osd.3`, `1 2, 5`. Undefined when a word is not an id. */
export function osdIDs(text: string): readonly number[] | undefined {
  const parts = text.split(/[\s,]+/).filter((part) => part !== '');
  if (parts.length === 0) return undefined;
  const ids: number[] = [];
  for (const part of parts) {
    const match = /^(?:osd\.)?(\d{1,9})$/.exec(part);
    if (match === null) return undefined;
    ids.push(Number(match[1]));
  }
  return [...new Set(ids)];
}

/** Reads the outcome of `runAction`: done with its undo, refused, or not known. */
export function resultOf(outcome: ActionOutcome): ChangeResult {
  switch (outcome.status) {
    case 'ok': {
      const answer = valueToJSON(outcome.value) as Record<string, unknown> | null;
      const undo = answer?.undo as { action?: string; input?: ChangeInput; text?: string } | undefined;
      // The message says what changed meanwhile, what the dry run would have refused with it, and the way back.
      const changed = words(answer?.window).length > 0;
      const text = typeof answer?.message === 'string' ? answer.message : 'Done.';
      return {
        tone: changed ? 'warning' : 'success', title: changed ? 'Done, and the cluster changed meanwhile' : 'Done', text,
        ...(undo?.action === undefined ? {} : { undo: { action: undo.action as ChangeAction, input: undo.input ?? {}, ...(undo.text === undefined ? {} : { text: undo.text }) } }),
      };
    }
    case 'error':
      // CONFLICT, INVALID_REQUEST, FORBIDDEN and PERMISSION_DENIED are the backend's refusals before or instead of a write; the rest says that the outcome is not known.
      return ['CONFLICT', 'INVALID_REQUEST', 'FORBIDDEN', 'PERMISSION_DENIED'].includes(outcome.code)
        ? { tone: 'warning', title: 'Not changed', text: outcome.message }
        : { tone: 'error', title: 'Outcome not known', text: outcome.message };
    case 'denied':
      return { tone: 'info', title: 'Not sent', text: 'The change was not sent.' };
    case 'cancelled':
      return { tone: 'info', title: 'Cancelled', text: 'The change was cancelled before an answer came: look at the cluster before you try again.' };
  }
}

type Props = {
  readonly connection: CephConnection;
  readonly cluster: ClusterBody;
  /** The cluster record's reference, with its incarnation: a change runs on it. */
  readonly reference: ResourceReference | undefined;
};

/** The changes of a cluster, or nothing on a connection that does not offer them. */
export function ChangesCard({ connection, cluster, reference }: Props) {
  const [flag, setFlag] = useState<string>(FLAGS[0]);
  const [osds, setOSDs] = useState('');
  const [pending, setPending] = useState<{ readonly action: ChangeAction; readonly input: ChangeInput } | undefined>();
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<ChangeResult | undefined>();
  // The dry run is a read of the connection: asked when a person presses, answered by the backend.
  const answer = useAnswer<unknown>(connection, 'plan_change', pending === undefined ? undefined : { action: pending.action, ...pending.input });
  const id = connection.connection;
  if (cluster.changes !== true || reference === undefined || id === undefined) return null;

  const plan = (action: ChangeAction, input: ChangeInput) => {
    setResult(undefined);
    setPending({ action, input });
  };
  const dry = answer.state === 'ready' ? planOf(answer.data) : undefined;
  const run = () => {
    const revision = dry?.revision;
    if (pending === undefined || revision === undefined) return;
    setRunning(true);
    runAction({ pluginID: PROVIDER, reviewed: true, request: { route: { connection: id }, reference, action: pending.action, input: jsonToValue({ ...pending.input, revision }) } })
      .then((outcome) => setResult(resultOf(outcome)))
      .catch(() => setResult({ tone: 'error', title: 'Outcome not known', text: 'The answer was lost: look at the cluster before you try again.' }))
      .finally(() => {
        setRunning(false);
        setPending(undefined);
      });
  };
  const ids = osdIDs(osds);
  const set = cluster.flags.includes(flag);
  return (
    <SectionCard title="Changes">
      <div className={styles.pad}>
        <Stack gap={12}>
          <Stack direction="row" gap={8} align="end">
            <Select label="Flag" value={flag} onValueChange={setFlag} options={FLAGS.map((name) => ({ value: name, label: name }))} />
            <Button onClick={() => plan(set ? 'unset-flag' : 'set-flag', { flag })}>{set ? 'Clear flag…' : 'Set flag…'}</Button>
          </Stack>
          <Stack direction="row" gap={8} align="end">
            <TextInput label="OSDs" placeholder="3 or osd.3, osd.5" value={osds} onValueChange={setOSDs} mono />
            <Button disabledReason={ids === undefined ? 'Name the OSDs by id.' : undefined} onClick={() => ids !== undefined && plan('out-osds', { osds: ids })}>Mark out…</Button>
            <Button disabledReason={ids === undefined ? 'Name the OSDs by id.' : undefined} onClick={() => ids !== undefined && plan('in-osds', { osds: ids })}>Mark in…</Button>
          </Stack>
          <Button variant="ghost" onClick={() => plan('remove-upmap-leftovers', {})}>Remove leftover upmap entries…</Button>
          {pending === undefined ? null : <Review plan={dry} failed={answer.state === 'failed' ? (answer.message ?? 'The dry run failed.') : undefined} running={running} onRun={run} onCancel={() => setPending(undefined)} />}
          {result === undefined ? null : (
            <Notice tone={result.tone} title={result.title} live="status"
              actions={result.undo === undefined ? undefined : <Button onClick={() => result.undo !== undefined && plan(result.undo.action, result.undo.input)}>{result.undo.text === undefined ? 'Undo…' : `Way back: ${result.undo.text}…`}</Button>}>
              {result.text}
            </Notice>
          )}
        </Stack>
      </div>
    </SectionCard>
  );
}

function Review({ plan, failed, running, onRun, onCancel }: { readonly plan: ChangePlan | undefined; readonly failed: string | undefined; readonly running: boolean; readonly onRun: () => void; readonly onCancel: () => void }) {
  if (failed !== undefined) return <Notice tone="warning" title="No dry run">{failed}</Notice>;
  if (plan === undefined) return <Notice tone="info" title="Computing what the change does…" />;
  const blocked = plan.blockers.length > 0 || plan.revision === undefined;
  return (
    <Stack gap={8}>
      {plan.blockers.length > 0 ? <Notice tone="warning" title="The plugin refuses this change">{plan.blockers.join(' ')}</Notice> : null}
      <ListRows label="What it does" rows={[...plan.changes, ...plan.warnings].map((line, at) => ({ id: String(at), title: line }))} />
      <Stack direction="row" gap={8}>
        <Button tone="danger" busy={running} disabledReason={blocked ? 'The plugin refuses it: see why above.' : undefined} onClick={onRun}>Run this change</Button>
        <Button variant="ghost" onClick={onCancel}>Cancel</Button>
      </Stack>
    </Stack>
  );
}
