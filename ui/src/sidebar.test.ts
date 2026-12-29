import { openable } from '@omniviewdev/runtime/ui/testing';
import { expect, test } from 'vitest';

import { contributionV1 } from './entry';
import { CLUSTERS_PAGE } from './ids';
import { sidebarNodes } from './sidebar';

test('the sidebar of a cluster leads back to the clusters, and the window can open every entry of it', () => {
  const nodes = sidebarNodes();
  expect(nodes[0]).toMatchObject({ id: CLUSTERS_PAGE, label: 'Clusters' });
  expect(openable(nodes, contributionV1.pages, true)).toEqual(nodes);
});
