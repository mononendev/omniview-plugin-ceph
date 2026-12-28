import type { ContributionV1 } from '@omniviewdev/runtime/ui/pages/v1';

import { BUCKET_TYPE, CLUSTER_TYPE, CRUSH_PAGE, HOST_TYPE, OVERVIEW_PAGE, PROVIDER, SHELVES_PAGE, SIMULATE_PAGE, SSH_PAGE } from './ids';
import { KIND_ENTRIES } from './kinds';
import { crushLink } from './links';
import { crushPage } from './pages/crush';
import { overviewPage } from './pages/overview';
import { shelvesPage } from './pages/shelves';
import { simulatePage } from './pages/simulate';
import { sshPage } from './pages/ssh';
import { PLUGIN_NAME, TILE } from './plugin';
import { sidebarNodes } from './sidebar';

// The bundle's one export: what this plugin contributes to the new shell (contribution contract, version 1). A connection opens on its Overview; the CRUSH map and the failure simulator are pages of their own, and every
// type with records has a list and a page of one object, made by one engine (`kinds/pages.tsx`) from the definition of the type.
export const contributionV1 = {
  plugin: { name: PLUGIN_NAME, accent: TILE.tone },
  rail: { icon: TILE.icon, label: PLUGIN_NAME },
  sidebar: {
    label: `${PLUGIN_NAME} resources`,
    title: PLUGIN_NAME,
    nodes: sidebarNodes(),
  },
  pages: {
    [OVERVIEW_PAGE]: overviewPage,
    [CRUSH_PAGE]: crushPage,
    [SIMULATE_PAGE]: simulatePage,
    [SHELVES_PAGE]: shelvesPage,
    [SSH_PAGE]: sshPage,
    ...Object.assign({}, ...KIND_ENTRIES.map((kind) => kind.pages)),
  },
  home: OVERVIEW_PAGE,
  palette: {
    // A record found by the palette opens its page. A host has none of its own: it is a place in the CRUSH map. The id of a bucket or a rule is a number that no page is addressed by, so those are not opened.
    resourceTarget: ({ provider, type, id }) => {
      if (provider !== PROVIDER) return undefined;
      if (type === CLUSTER_TYPE) return { page: OVERVIEW_PAGE };
      if (type === HOST_TYPE) return crushLink({ select: id });
      if (type === BUCKET_TYPE) return { page: CRUSH_PAGE };
      const kind = KIND_ENTRIES.find((candidate) => candidate.type === type);
      return kind === undefined ? undefined : { page: kind.detailPage, params: kind.identity === 'name' ? { name: id, id } : { id } };
    },
  },
} satisfies ContributionV1;
