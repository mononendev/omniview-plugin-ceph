import { Button, DataView, KindTile, Notice, PageHeader, ResourceCard, Stack, Status, type DataViewState, type ResourceCardMetric } from '@omniviewdev/kit';
import type { ConnectionV1, ConnectionsHostV1, CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo, useState, useSyncExternalStore } from 'react';

import { timeWords } from '../ceph';
import { HOST_KEY_CLASSES, useStartFailures, type StartFailure } from '../data/startFailures';
import { CLUSTERS_PAGE } from '../ids';
import { PLUGIN_NAME, TILE } from '../plugin';
import { HostKeySheet } from '../ssh/hostKeySheet';

// The start page of the plugin (its `landing`): every cluster of the plugin's files, a card each, and for each one that did not start, why, in the plugin's own words and with what helps. It is a page of scope
// `plugin`, read in no connection, so it is there when no cluster has started: the only page on which a host key can be approved before the first start, and on which the window lets the plugin say why a start
// failed in more than the window's one line. The host's list is the state of the connections; the plugin keeps none of its own.

/** What a verb came to when the window has nothing to add: a start that failed is said by the reason of its cluster. `connect` is set for a Connect that failed, which a cluster that is connected since outlives. */
type Answer = { readonly key: string; readonly title: string; readonly text: string; readonly connect?: true };

const sshOf = (connection: ConnectionV1): boolean => connection.labels.ssh === 'configured';

/** The facts of a cluster that its connection's labels give: where it was read from, its hosts and how ceph runs. */
function factsOf(connection: ConnectionV1): readonly ResourceCardMetric[] {
  const { labels } = connection;
  const facts: ResourceCardMetric[] = [];
  if (labels.hosts !== undefined) facts.push({ label: 'Hosts', value: labels.hosts });
  if (labels.kube_context !== undefined) facts.push({ label: 'Kubernetes context', value: labels.kube_context });
  else if (labels.ssh_user !== undefined) facts.push({ label: 'SSH user', value: labels.ssh_user });
  else if (labels.ssh !== undefined) facts.push({ label: 'SSH', value: labels.ssh });
  if (labels.source !== undefined) facts.push({ label: 'From', value: labels.source });
  return facts;
}

/**
 * Why a cluster is not connected, as the page says it: the plugin's own words of its last failed start, else the window's line, else nothing. A cluster that started and runs still (`started`) lost its connection
 * after the start: the plugin's refresh tries again by itself, and it is not said to have failed to start.
 */
function whyOf(connection: ConnectionV1, failure: StartFailure | undefined, started: string | undefined): { readonly title: string; readonly text: string } | undefined {
  if (connection.state === 'connected' || connection.busy === 'connecting') return undefined;
  if (failure !== undefined) {
    const at = timeWords(failure.at);
    return { title: `${connection.name}: ${failure.title === '' ? 'did not start' : failure.title}`, text: [failure.message, ...failure.suggestions, ...(at === undefined ? [] : [`(${at})`])].join(' ') };
  }
  if (connection.reason === undefined) return undefined;
  if (started !== undefined) {
    const at = timeWords(started);
    return { title: `${connection.name}: lost its connection`, text: [connection.reason, ...(at === undefined ? [] : [`It started at ${at}.`]), 'The plugin tries again by itself.'].join(' ') };
  }
  return { title: `${connection.name}: did not start`, text: connection.reason };
}

type CardProps = {
  readonly connection: ConnectionV1;
  readonly failure: StartFailure | undefined;
  readonly connections: ConnectionsHostV1;
  readonly say: (answer: Answer | undefined) => void;
  readonly checkKey: (connection: ConnectionV1) => void;
};

function Card({ connection, failure, connections, say, checkKey }: CardProps) {
  const busy = connection.busy === undefined ? undefined : connection.word;
  const disabled = busy === undefined ? {} : { disabledReason: busy };
  const connected = connection.state === 'connected';
  const open = () => {
    say(undefined);
    void connections.open(connection.key).then((result) => say(result.ok ? undefined : { key: connection.key, title: `Couldn't open ${connection.name}`, text: result.reason }));
  };
  const connect = () => {
    say(undefined);
    void connections.connect(connection.key).then((result) => say(result.ok || result.cancelled === true ? undefined : { key: connection.key, title: `Couldn't connect ${connection.name}`, text: result.reason, connect: true }));
  };
  const disconnect = () => void connections.disconnect(connection.key).then((result) => say(result.ok || result.cancelled === true ? undefined : { key: connection.key, title: `Couldn't disconnect ${connection.name}`, text: result.reason }));
  const failed = !connected && busy === undefined && (failure !== undefined || connection.role === 'error');
  return (
    <ResourceCard
      title={connection.name}
      lead={<KindTile icon={TILE.icon} tone={TILE.tone} size={20} />}
      status={<Status role={busy === undefined ? connection.role : 'progress'}>{busy ?? connection.word}</Status>}
      meta={failed ? (failure?.title || connection.reason) : connection.description}
      metrics={factsOf(connection)}
      tone={failed ? 'error' : undefined}
      actions={
        <>
          <Button size="row" icon="arrow-right" {...disabled} onClick={open}>
            Open
          </Button>
          {connected ? (
            <Button size="row" variant="ghost" icon="unplug" {...disabled} onClick={disconnect}>
              Disconnect
            </Button>
          ) : (
            <Button size="row" variant="ghost" icon="plug" {...disabled} onClick={connect}>
              Connect
            </Button>
          )}
          {sshOf(connection) ? (
            <Button size="row" variant="ghost" icon="key-round" onClick={() => checkKey(connection)}>
              Check host key
            </Button>
          ) : null}
        </>
      }
    />
  );
}

/** What the body says: the cards, reading the window's list, a list that could not be read, or no cluster at all. */
function bodyState(loaded: boolean, failed: boolean, total: number, refresh: () => void, settings: CustomPageContextV1['settings']): DataViewState {
  if (!loaded) return { kind: 'loading' };
  if (total > 0) return { kind: 'ready' };
  return failed
    ? { kind: 'error', title: "Couldn't read the clusters", onRetry: refresh }
    : {
        kind: 'empty',
        title: 'No Ceph cluster is configured',
        hint: "Clusters are read from the files that this plugin's settings list: its own cluster file and the cluster file of the Proxmox VE plugin. The README has an example.",
        ...(settings === undefined ? {} : { action: { label: 'Open settings', onSelect: () => settings.open() } }),
      };
}

function Clusters({ context }: { readonly context: CustomPageContextV1 }) {
  const { connections, settings } = context;
  const view = useSyncExternalStore(connections.subscribe, connections.getSnapshot);
  // Read the failures again whenever a connection's state changes: a start that ended has a reason, or none any more.
  const version = useMemo(() => view.connections.map((connection) => `${connection.key}:${connection.state}:${connection.busy ?? ''}`).join('\n'), [view.connections]);
  const starts = useStartFailures(version);
  const [answer, setAnswer] = useState<Answer>();
  const [keyOf, setKeyOf] = useState<ConnectionV1>();
  const refresh = () => void connections.refresh();

  // What a verb came to is told only of a cluster that has no reason of its own on the page: else the same failure stood there twice, the second time in the window's words.
  const told = new Set<string>();
  const reasons = view.connections.flatMap((connection) => {
    const failure = starts.failures?.get(connection.key);
    const why = whyOf(connection, failure, starts.started.get(connection.key));
    if (why === undefined) return [];
    told.add(connection.key);
    const offerKey = sshOf(connection) && (failure === undefined || failure.class === '' || HOST_KEY_CLASSES.has(failure.class));
    return [
      <Notice
        key={connection.key}
        tone="error"
        title={why.title}
        actions={
          <>
            {offerKey ? (
              <Button size="row" icon="key-round" onClick={() => setKeyOf(connection)}>
                Check host key
              </Button>
            ) : null}
            <Button size="row" onClick={() => void connections.connect(connection.key)}>
              Connect
            </Button>
          </>
        }
      >
        {why.text}
      </Notice>,
    ];
  });

  const header = (
    <Stack gap={8}>
      <PageHeader title={PLUGIN_NAME} subtitle="Clusters" tile={TILE} commands={{ utility: { id: 'refresh', label: 'Refresh clusters', icon: 'refresh', onSelect: refresh } }} />
      {view.failed && view.connections.length > 0 ? (
        <Notice tone="warning" actions={<Button size="row" onClick={refresh}>Try again</Button>}>
          Couldn't refresh the clusters
        </Notice>
      ) : null}
      {starts.failed === undefined ? null : <Notice tone="warning" title="Why a cluster did not start could not be read">{starts.failed}</Notice>}
      {reasons}
      {answer === undefined || told.has(answer.key) || (answer.connect === true && view.connections.some((connection) => connection.key === answer.key && connection.state === 'connected')) ? null : (
        <Notice tone="warning" title={answer.title} live="status" dismiss={{ label: 'Dismiss', onDismiss: () => setAnswer(undefined) }}>
          {answer.text}
        </Notice>
      )}
    </Stack>
  );

  return (
    <>
      <DataView<ConnectionV1>
        label="Clusters"
        header={header}
        cards={{
          items: view.connections,
          getKey: (connection) => connection.key,
          renderCard: (connection) => <Card connection={connection} failure={starts.failures?.get(connection.key)} connections={connections} say={setAnswer} checkKey={setKeyOf} />,
        }}
        footer={{ shown: view.connections.length, total: { kind: 'exact', value: view.connections.length }, noun: 'cluster', plural: 'clusters' }}
        state={bodyState(view.loaded, view.failed, view.connections.length, refresh, settings)}
      />
      {keyOf === undefined ? null : (
        <HostKeySheet
          connection={keyOf.key}
          name={keyOf.name}
          onClose={() => setKeyOf(undefined)}
          // An approved key is used at once: the cluster connects, and its card and reason say how that went.
          onTrusted={() => connections.connect(keyOf.key).then((result) => result.ok)}
        />
      )}
    </>
  );
}

/** The start page: read in no connection, it fills its pane with the clusters. */
export const clustersPage = { kind: 'custom', scope: 'plugin', title: 'Clusters', icon: TILE.icon, layout: 'pane', Body: Clusters } satisfies CustomPageV1;

export { CLUSTERS_PAGE };
