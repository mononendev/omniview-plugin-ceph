import { Button, EmptyState } from '@omniviewdev/kit';
import type { CustomPageContextV1 } from '@omniviewdev/runtime/ui/pages/v1';

import type { CephConnection } from '../data/connection';
import { sshLink } from '../links';
import { hostKeyRefused } from '../ssh/hostKey';
import styles from './parts.module.css';

/** What a page shows for a connection that did not start: why, and the way to its SSH access. For a refused host key that way comes first, because a retry is refused again until a person approved the key. */
export function NotOpen({ connection, openPage }: { readonly connection: Pick<CephConnection, 'connection' | 'message' | 'retry'>; readonly openPage: CustomPageContextV1['openPage'] }) {
  const id = connection.connection;
  const ssh = id === undefined || openPage === undefined ? undefined : () => openPage(sshLink(id));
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
    </div>
  );
}
