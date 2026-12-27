import { expect, test } from 'vitest';

import { contributionV1 } from './entry';
import { OVERVIEW_PAGE } from './kinds';
import { sidebarNodes } from './sidebar';

const pages = contributionV1.pages as Record<string, { kind: string; scope?: string }>;

test('the plugin opens on its Overview, a page of a connection', () => {
  expect(contributionV1.home).toBe(OVERVIEW_PAGE);
  expect(pages[OVERVIEW_PAGE]).toMatchObject({ kind: 'custom', scope: 'connection' });
});

test('the sidebar opens only pages the plugin has', () => {
  for (const node of sidebarNodes()) expect(pages[node.id]).toBeDefined();
});
