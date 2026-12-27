import type { SidebarNodeV1 } from '@omniviewdev/runtime/ui/pages/v1';

import { OVERVIEW_PAGE } from './kinds';

/** The sidebar of a connection: the Overview. */
export function sidebarNodes(): readonly SidebarNodeV1[] {
  return [{ id: OVERVIEW_PAGE, label: 'Overview', icon: 'layout-template' }];
}
