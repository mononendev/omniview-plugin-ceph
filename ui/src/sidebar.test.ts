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

test('the Storage group lists the explorer pages after the pools, each opening its own page', () => {
  const storage = sidebarNodes().find((node) => node.id === 'group-storage');
  const labels = (storage?.children ?? []).map((node) => node.label);
  expect(labels).toEqual(expect.arrayContaining(['Pools', 'Block images', 'S3 buckets', 'S3 users']));
  expect(labels.indexOf('Block images')).toBeGreaterThan(labels.indexOf('Pools'));
  for (const id of ['list-rbd-image', 'list-s3-bucket', 'list-s3-user']) expect(contributionV1.pages).toHaveProperty(id);
});
