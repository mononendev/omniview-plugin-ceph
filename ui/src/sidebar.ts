import type { SidebarNodeV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { typeVisualKey } from '@omniviewdev/runtime/ui/v2';

import { CRUSH_PAGE, OVERVIEW_PAGE, PROVIDER, SHELVES_PAGE, SIMULATE_PAGE } from './ids';
import { SERVICE_KINDS, STORAGE_KINDS, type KindEntry } from './kinds';

const leaf = (kind: KindEntry): SidebarNodeV1 => ({ id: kind.listPage, label: kind.label, icon: kind.icon, visual: typeVisualKey(PROVIDER, kind.type) });

/** The sidebar of a connection: how the cluster stands, how its data is protected, what a failure does, and then the services. */
export function sidebarNodes(): readonly SidebarNodeV1[] {
  return [
    { id: OVERVIEW_PAGE, label: 'Overview', icon: 'layout-template' },
    { id: CRUSH_PAGE, label: 'CRUSH map', icon: 'network', keywords: ['topology', 'rule', 'placement', 'object'] },
    { id: SIMULATE_PAGE, label: 'Failure simulator', icon: 'flask-conical', keywords: ['shelf', 'outage', 'host', 'loss'] },
    { id: SHELVES_PAGE, label: 'Shelves', icon: 'server', keywords: ['shelf', 'slot', 'enclosure', 'drive', 'disk', 'bay'] },
    { id: 'group-storage', label: 'Storage', icon: 'database', expanded: true, children: STORAGE_KINDS.map(leaf) },
    { id: 'group-services', label: 'Services', icon: 'server', expanded: true, children: SERVICE_KINDS.map(leaf) },
  ];
}
