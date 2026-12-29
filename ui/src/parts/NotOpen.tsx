import { Button, EmptyState } from '@omniviewdev/kit';
import type { CustomPageContextV1 } from '@omniviewdev/runtime/ui/pages/v1';

import type { CephConnection } from '../data/connection';
import { CLUSTERS_PAGE } from '../ids';
import { sshLink } from '../links';
import { hostKeyRefused } from '../ssh/hostKey';
import styles from './parts.module.css';

/**
 * What a page shows for a connection that did not start: why, and the ways on. The window says a failed start in one line of its own, so the Clusters page, which says it in the plugin's words with its advice,
 * is one press away; for a refused host key the SSH dialog comes first, because a retry is refused again until a person approved the key. A page opened with no connection says so, and leads to the Clusters page.
 */
export function NotOpen({ connection, openPage }: { readonly connection: Pick<CephConnection, 'connection' | 'message' | 'retry'>; readonly openPage: CustomPageContextV1['openPage'] }) {
  const id = connection.connection;
  const clusters = openPage === undefined ? undefined : () => openPage({ page: CLUSTERS_PAGE });
  if (id === undefined) {
    return (
      <div className={styles.notOpen}>
        <EmptyState icon="database" title="No cluster is open" hint={connection.message} {...(clusters === undefined ? {} : { action: { label: 'Open the Clusters page', icon: 'arrow-right', onSelect: clusters } })} />
      </div>
    );
  }
  const ssh = openPage === undefined ? undefined : () => openPage(sshLink(id));
  const refused = hostKeyRefused(connection.message);
  return (
    <div className={styles.notOpen}>
      <EmptyState
        icon={refused ? 'key-round' : 'octagon-x'}
        title={refused ? 'The SSH host key was refused' : 'This connection is not open'}
        hint={connection.message}
        action={refused && ssh !== undefined ? { label: 'SSH host key', icon: 'key-round', onSelect: ssh } : { label: 'Retry', onSelect: connection.retry }}
      />
      {ssh === undefined ? null : refused ? (
        <Button variant="ghost" onClick={connection.retry}>Retry</Button>
      ) : (
        <Button variant="ghost" onClick={ssh}>SSH host key</Button>
      )}
      {clusters === undefined ? null : (
        <Button variant="ghost" onClick={clusters}>Why it did not start</Button>
      )}
    </div>
  );
}
