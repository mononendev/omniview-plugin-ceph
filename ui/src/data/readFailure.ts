import { jsonToValue, useBinding, valueToJSON, type ReadBinding } from '@omniviewdev/runtime/ui/v2';
import { useMemo, useState } from 'react';

import { ACTIONS } from '../ids';
import { objectOf } from '../ssh/hostKey';

// Why a read action failed, in the plugin's own words. The window says every failed read in one sentence of its own ("This data could not be read."), so the backend keeps the last failure of each read (`read-failure`,
// `pkg/plugin/reads.go`) and a page that shows a failure reads it there.

export type FailedRead = { readonly plugin: string; readonly connection: string; readonly action: string; /** The input of the action, as JSON. */ readonly input: string; /** The code of the failure, as the window knows it. */ readonly code: string | undefined };

/**
 * The reason in an answer of `read-failure` (as JSON) for a failure with this code, or undefined when the plugin does not know one: the reason of an earlier failure is not the reason of this one. A failure that the host
 * tells by its phase alone has no code (undefined): the last failure that the plugin kept for this read is its reason.
 */
export function reasonOf(answer: unknown, code: string | undefined): string | undefined {
  const told = objectOf(answer);
  return told?.known === true && (code === undefined || told.code === code) && typeof told.message === 'string' && told.message !== '' ? told.message : undefined;
}

let question = Date.now();
const nextQuestion = (): number => (question += 1);

/** Why `read` failed; undefined while nothing failed, until it is known, and when it cannot be read. Each failure asks once: `at` makes it another question than the one before. */
export function useReadFailure(read: FailedRead | undefined): string | undefined {
  const key = read === undefined ? undefined : JSON.stringify([read.plugin, read.connection, read.action, read.input, read.code]);
  const [asked, setAsked] = useState<{ readonly key: string; readonly at: number }>();
  if (asked?.key !== key) setAsked(key === undefined ? undefined : { key, at: nextQuestion() });
  const binding = useMemo<ReadBinding | undefined>(() => {
    if (key === undefined || asked?.key !== key) return undefined;
    const [plugin, connection, action, input] = JSON.parse(key) as [string, string, string, string];
    return { source: 'read', plugin, action: ACTIONS.readFailure, target: { route: { connection } }, params: jsonToValue({ action, input, at: asked.at }) };
  }, [key, asked]);
  const { data } = useBinding(binding);
  return binding === undefined || data === undefined ? undefined : reasonOf(valueToJSON(data), read?.code);
}
