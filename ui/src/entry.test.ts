import { expect, test } from 'vitest';

import { contributionV1 } from './entry';
import { OVERVIEW_PAGE } from './ids';
import { sidebarNodes } from './sidebar';

const pages = contributionV1.pages as Record<string, { kind: string; scope?: string }>;

test('the plugin opens on its Overview, a page of a connection', () => {
  expect(contributionV1.home).toBe(OVERVIEW_PAGE);
  expect(pages[OVERVIEW_PAGE]).toMatchObject({ kind: 'custom', scope: 'connection' });
});

test('the sidebar opens only pages the plugin has', () => {
  const leaves = sidebarNodes().flatMap((node) => ('children' in node && node.children !== undefined ? node.children : [node]));
  expect(leaves.length).toBeGreaterThan(5);
  for (const node of leaves) expect(pages[node.id], node.id).toBeDefined();
});
