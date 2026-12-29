import type { SidebarContextV1, SidebarNodeV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { typeVisualKey } from '@omniviewdev/runtime/ui/v2';
import { useMemo, useSyncExternalStore } from 'react';

import { CLUSTERS_PAGE, CRUSH_PAGE, OVERVIEW_PAGE, PROVIDER, SHELVES_PAGE, SIMULATE_PAGE } from './ids';
import { SERVICE_KINDS, STORAGE_KINDS, type KindEntry } from './kinds';
import { EXPLORER_ENTRIES } from './kinds/storage';

const leaf = (kind: KindEntry): SidebarNodeV1 => ({ id: kind.listPage, label: kind.label, icon: kind.icon, visual: typeVisualKey(PROVIDER, kind.type) });

/** The sidebar of a connection: the way back to the clusters, how the cluster stands, how its data is protected, what a failure does, and then the services. */
export function sidebarNodes(): readonly SidebarNodeV1[] {
  return [
    // The way back: the window has none on a page of a cluster.
    { id: CLUSTERS_PAGE, label: 'Clusters', icon: 'house' },
    { id: OVERVIEW_PAGE, label: 'Overview', icon: 'layout-template' },
    { id: CRUSH_PAGE, label: 'CRUSH map', icon: 'network', keywords: ['topology', 'rule', 'placement', 'object'] },
    { id: SIMULATE_PAGE, label: 'Failure simulator', icon: 'flask-conical', keywords: ['shelf', 'outage', 'host', 'loss'] },
    { id: SHELVES_PAGE, label: 'Shelves', icon: 'server', keywords: ['shelf', 'slot', 'enclosure', 'drive', 'disk', 'bay'] },
    {
      id: 'group-storage', label: 'Storage', icon: 'database', expanded: true,
      children: [
        ...STORAGE_KINDS.map(leaf),
        ...EXPLORER_ENTRIES.map((entry): SidebarNodeV1 => ({ id: entry.listPage, label: entry.label, icon: entry.icon, visual: typeVisualKey(PROVIDER, entry.type), keywords: [...entry.keywords] })),
      ],
    },
    { id: 'group-services', label: 'Services', icon: 'server', expanded: true, children: SERVICE_KINDS.map(leaf) },
  ];
}

/**
 * The sidebar's data hook. On a page of a connection it is the tree above. On the Clusters page, which is read in no connection, it is the navigator: the page itself, then each cluster, which opens its Overview
 * (the window starts it first, and says why when that fails), with its state while it is not connected.
 */
export function useSidebarNodes({ route, connections }: SidebarContextV1): readonly SidebarNodeV1[] | undefined {
  const view = useSyncExternalStore(connections.subscribe, connections.getSnapshot);
  const landing = route.page === CLUSTERS_PAGE;
  const tree = useMemo(() => sidebarNodes(), []);
  const navigator = useMemo(
    () =>
      landing && view.loaded
        ? [
            { id: CLUSTERS_PAGE, label: 'Clusters', icon: 'house' } satisfies SidebarNodeV1,
            ...view.connections.map(
              (connection): SidebarNodeV1 => ({ id: `connection:${connection.key}`, label: connection.name, icon: 'database', connection: connection.key, ...(connection.state === 'connected' ? {} : { status: { role: connection.role, label: connection.word } }) }),
            ),
          ]
        : undefined,
    [landing, view],
  );
  return landing ? navigator : tree;
}
