import { useConnectionReadiness, useConnections, useResourceTypes } from '@omniviewdev/runtime/ui/v2';
import { useEffect, useMemo, useRef, useState } from 'react';

/** What a page reads about the connection it is in, before it reads anything of Ceph. */
export type CephConnection = {
  readonly plugin: string;
  /** The connection the route names. Absent while the window has not chosen one: nothing is read. */
  readonly connection: string | undefined;
  /** What a person calls the connection, once it is known. */
  readonly name: string | undefined;
  /** `loading` until the connection is connected and its catalog is read; `failed` when either cannot be. */
  readonly status: 'loading' | 'failed' | 'ready';
  readonly message: string | undefined;
  /** Asks again for what failed. */
  readonly retry: () => void;
  /** The type ids the cluster serves, once the catalog is read. */
  readonly types: ReadonlySet<string> | undefined;
};

/** What a page of a connection says when its route names none, and the plugin has several or none. */
export const NO_CLUSTER = 'No cluster is chosen. Choose one on the Clusters page of the plugin.';
export const NO_CLUSTERS = "No Ceph cluster is configured. The Clusters page of the plugin says where clusters are read from.";

/**
 * The connection a page is read in: its readiness (a read never connects, so the page starts a connection it finds stopped) and the catalog of what the cluster serves. Everything a Ceph page reads goes through it,
 * so that the lists, the detail pages and the Overview wait for, and fail with, the same thing.
 */
export function useCephConnection(plugin: string, routed: string | undefined): CephConnection {
  // A route that names no connection is read in the plugin's only connection, as the window does; with several, none is chosen.
  const { connections: listed } = useConnections({ plugin });
  const only = listed.data?.length === 1 ? listed.data[0]?.id : undefined;
  const connection = routed !== undefined && routed !== '' ? routed : only;
  const named = connection !== undefined && connection !== '';
  const readiness = useConnectionReadiness({ pluginID: plugin, connectionID: connection ?? '', enabled: named });
  const { phase, connect } = readiness;
  // A page that finds its connection stopped asks for it once. A person who then disconnects it is not connected again: the page says so, with a Retry that connects.
  const asked = useStartedOnce(named && phase === 'disconnected', connection, connect);
  const route = useMemo(() => ({ connection: connection ?? '' }), [connection]);
  const connected = named && phase === 'connected';
  const { resourceTypes } = useResourceTypes({ pluginID: plugin, route, enabled: connected });
  const catalog = resourceTypes.data;
  const types = useMemo(() => (catalog === undefined ? undefined : new Set(catalog.map((type) => type.type))), [catalog]);
  const { retry } = readiness;
  const { refetch } = resourceTypes;
  const catalogFailed = resourceTypes.error !== null && resourceTypes.error !== undefined;
  const again = useMemo(
    () => () => {
      void (connected && catalogFailed ? refetch() : phase === 'disconnected' ? connect() : retry());
    },
    [connected, catalogFailed, phase, refetch, retry, connect],
  );

  const name = readiness.connection?.name;
  if (!named) {
    // A page of a connection opened with none says so, and never waits for a connection that nobody chose.
    return listed.isPending
      ? { plugin, connection, name, status: 'loading', message: undefined, retry: again, types: undefined }
      : { plugin, connection, name, status: 'failed', message: listed.data?.length === 0 ? NO_CLUSTERS : NO_CLUSTER, retry: again, types: undefined };
  }
  if (phase === 'disconnected' && asked) {
    return { plugin, connection, name, status: 'failed', message: 'The connection is not connected.', retry: again, types: undefined };
  }
  if (phase === 'checking' || phase === 'disconnected' || phase === 'connecting') {
    return { plugin, connection, name, status: 'loading', message: undefined, retry: again, types: undefined };
  }
  if (phase !== 'connected') {
    return { plugin, connection, name, status: 'failed', message: readiness.message ?? 'The connection could not be opened.', retry: again, types: undefined };
  }
  if (catalogFailed) {
    return { plugin, connection, name, status: 'failed', message: 'The resource types of this cluster could not be read.', retry: again, types: undefined };
  }
  if (types === undefined) {
    return { plugin, connection, name, status: 'loading', message: undefined, retry: again, types: undefined };
  }
  return { plugin, connection, name, status: 'ready', message: undefined, retry: again, types };
}

/**
 * Starts the connection once for this page and connection while `when` holds, and says whether the host has answered: a connection that is stopped again after that is left stopped.
 */
export function useStartedOnce(when: boolean, connection: string | undefined, start: () => Promise<void>): boolean {
  const asking = useRef<string | undefined>(undefined);
  const [answeredFor, setAnsweredFor] = useState<string | undefined>(undefined);
  useEffect(() => {
    if (when && asking.current !== connection) {
      asking.current = connection;
      void start()
        .catch(() => {})
        .finally(() => setAnsweredFor(connection));
    }
  }, [when, connection, start]);
  return connection !== undefined && answeredFor === connection;
}
