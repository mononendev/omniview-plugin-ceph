import { callAction, jsonToValue, parseAppError, valueToJSON, type PluginActionRequest } from '@omniviewdev/runtime/ui/v2';
import { useEffect, useState } from 'react';

import { PROVIDER } from '../ids';
import { objectOf } from '../ssh/hostKey';

// Why a connection did not start, in the plugin's own words. The window says a failed start in words of its own for some classes ("Access denied"), and drops a reason that names a file in the home
// directory, so the backend keeps the last failed start of each connection (`start-failures`, `pkg/plugin/starts.go`) and the start page reads it there. A page of scope `plugin` alone may run it.

/** The last failed start of one connection. */
export type StartFailure = {
  readonly connection: string;
  readonly code: string;
  readonly title: string;
  readonly message: string;
  readonly suggestions: readonly string[];
  /** The class of an SSH failure (`host_key_unknown`, `auth`, `local_file`, …), else empty. */
  readonly class: string;
  /** The node an SSH failure is about, else empty. */
  readonly node: string;
  /** When it failed, as ISO 8601. */
  readonly at: string;
};

const ACTION = 'start-failures';

const text = (value: unknown): string => (typeof value === 'string' ? value : '');

/** Reads the answer of `start-failures` (as JSON) into the failures by connection key. */
export function startFailuresOf(answer: unknown): ReadonlyMap<string, StartFailure> {
  const listed = objectOf(answer)?.failures;
  const out = new Map<string, StartFailure>();
  for (const item of Array.isArray(listed) ? listed : []) {
    const failure = objectOf(item);
    if (failure === undefined) continue;
    const connection = text(failure.connection);
    if (connection === '') continue;
    out.set(connection, {
      connection,
      code: text(failure.code),
      title: text(failure.title),
      message: text(failure.message),
      suggestions: Array.isArray(failure.suggestions) ? failure.suggestions.filter((line): line is string => typeof line === 'string' && line !== '') : [],
      class: text(failure.class),
      node: text(failure.node),
      at: text(failure.at),
    });
  }
  return out;
}

/** The classes of a failure that the SSH host-key dialog is the way out of. */
export const HOST_KEY_CLASSES: ReadonlySet<string> = new Set(['host_key_unknown', 'host_key_changed', 'host_key_revoked', 'host_key_refused']);

/** Reads when each connection that runs started (ISO 8601), by connection key, from the answer of `start-failures`. */
export function startedOf(answer: unknown): ReadonlyMap<string, string> {
  const listed = objectOf(objectOf(answer)?.started);
  const out = new Map<string, string>();
  for (const [connection, at] of Object.entries(listed ?? {})) {
    if (typeof at === 'string' && at !== '') out.set(connection, at);
  }
  return out;
}

export type StartFailuresRead = {
  /** By connection key; undefined until the first answer. */
  readonly failures: ReadonlyMap<string, StartFailure> | undefined;
  /** When each connection that runs started, by connection key: one that started and then lost its cluster did not fail to start. */
  readonly started: ReadonlyMap<string, string>;
  /** Why they could not be read. */
  readonly failed: string | undefined;
};

/** The last failed start of each connection, read again whenever `version` changes: the page passes what it knows of the connections' states, so a start that ended is read at once. */
export function useStartFailures(version: string): StartFailuresRead {
  const [read, setRead] = useState<StartFailuresRead>({ failures: undefined, started: new Map(), failed: undefined });
  useEffect(() => {
    const abort = new AbortController();
    const request: PluginActionRequest = { route: { connection: '' }, action: ACTION, input: jsonToValue({}) };
    callAction({ pluginID: PROVIDER, request, signal: abort.signal })
      .then((answer) => {
        if (abort.signal.aborted) return;
        const json = valueToJSON(answer);
        setRead({ failures: startFailuresOf(json), started: startedOf(json), failed: undefined });
      })
      .catch((failure: unknown) => {
        if (!abort.signal.aborted) setRead((previous) => ({ failures: previous.failures, started: previous.started, failed: parseAppError(failure).detail }));
      });
    return () => abort.abort();
  }, [version]);
  return read;
}
