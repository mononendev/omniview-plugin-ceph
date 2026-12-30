import { useBinding, type ResourcesBinding } from '@omniviewdev/runtime/ui/v2';
import { useMemo } from 'react';

import type { CephConnection } from './connection';

/**
 * Lists a kind of the explorer to the host while a page of it is open. The host finds a record (its palette search, its graph) only in what it lists, and the
 * explorer's kinds serve the records that its pages read: this binding reads the store of the kind, never rbd or radosgw-admin, so it costs nothing before a page
 * has read something. Nothing is asked before the connection is ready and its catalog serves the kind.
 */
export function useListed(connection: CephConnection, type: string): void {
  const { plugin, status, types } = connection;
  const id = connection.connection;
  const binding = useMemo<ResourcesBinding | undefined>(
    () => (status === 'ready' && id !== undefined && id !== '' && types?.has(type) === true ? { source: 'resources', plugin, connection: id, type } : undefined),
    [status, id, types, plugin, type],
  );
  useBinding(binding);
}
