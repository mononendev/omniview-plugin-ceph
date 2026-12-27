import type { ContributionV1 } from '@omniviewdev/runtime/ui/pages/v1';

import { OVERVIEW_PAGE } from './kinds';
import { overviewPage } from './pages/overview';
import { PLUGIN_NAME, TILE } from './plugin';
import { sidebarNodes } from './sidebar';

// The bundle's one export: what this plugin contributes to the new shell (contribution contract, version 1). A connection opens on its Overview.
export const contributionV1 = {
  plugin: { name: PLUGIN_NAME, accent: TILE.tone },
  rail: { icon: TILE.icon, label: PLUGIN_NAME },
  sidebar: {
    label: `${PLUGIN_NAME} resources`,
    title: PLUGIN_NAME,
    nodes: sidebarNodes(),
  },
  pages: { [OVERVIEW_PAGE]: overviewPage },
  home: OVERVIEW_PAGE,
} satisfies ContributionV1;
