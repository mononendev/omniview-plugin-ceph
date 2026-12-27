import { Button, EmptyState, Notice, PageHeader, Stack, Text, ViewFrame } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useState, useSyncExternalStore } from 'react';

import { TILE } from '../plugin';
import { HostKeySheet } from '../ssh/hostKeySheet';

const TITLE = 'SSH access';

/**
 * How one connection is reached over SSH, and the dialog that approves a host key. It is a page of the plugin and not of the connection: a connection whose host key is refused does not start, and the window lets only a page of
 * scope `plugin` run an action without a started connection. The Overview of the connection opens it, and `connections.open` leads back once the connection is up.
 */
function SSHPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { connections, route } = context;
  const id = route.params.id ?? '';
  const view = useSyncExternalStore(connections.subscribe, connections.getSnapshot);
  const connection = view.connections.find((candidate) => candidate.key === id);
  const [open, setOpen] = useState(true);
  const [trusted, setTrusted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [refused, setRefused] = useState<string>();

  const connect = async () => {
    setBusy(true);
    setRefused(undefined);
    setTrusted(false);
    const result = await connections.open(id);
    setBusy(false);
    if (!result.ok) setRefused(result.reason);
  };

  let body;
  if (connection === undefined) {
    body = view.loaded ? (
      <EmptyState icon="octagon-x" title="This connection does not exist" hint={view.failed ? 'The list of connections could not be read.' : 'It may have been removed. Open the page from the Overview of a connection.'} />
    ) : (
      <EmptyState icon="loader" title="Reading the connections" />
    );
  } else {
    const reason = refused ?? connection.reason;
    body = (
      <Stack gap={12}>
        {trusted ? (
          <Notice tone="success" title="The host key is approved">
            Connect now. The next node can offer a key of its own, which needs the same approval.
          </Notice>
        ) : reason === undefined ? null : (
          <Notice tone="error" title="The connection did not start" live="status">
            {reason}
          </Notice>
        )}
        <Text as="p" tone="muted">
          The plugin runs ceph on a node of the cluster over SSH. It uses a node only when its host key is known.
        </Text>
        <Stack direction="row" gap={8}>
          <Button variant="primary" onClick={() => void connect()} busy={busy}>
            {connection.state === 'connected' ? 'Open the Overview' : 'Connect and open the Overview'}
          </Button>
          <Button onClick={() => setOpen(true)}>SSH host key</Button>
        </Stack>
        {open ? <HostKeySheet connection={id} name={connection.name} onClose={() => setOpen(false)} onTrusted={() => setTrusted(true)} /> : null}
      </Stack>
    );
  }
  return (
    <ViewFrame label={TITLE} header={<PageHeader title={TITLE} tile={{ ...TILE, icon: 'key-round' }} {...(connection === undefined ? {} : { subtitle: connection.name, state: { label: connection.word, role: connection.role } })} />}>
      {body}
    </ViewFrame>
  );
}

export const sshPage = { kind: 'custom', scope: 'plugin', title: TITLE, icon: 'key-round', layout: 'frame', subject: 'id', Body: SSHPage } satisfies CustomPageV1;
