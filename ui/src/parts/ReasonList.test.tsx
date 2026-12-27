// @vitest-environment jsdom
import { expect, test } from 'vitest';

import { nothingWrong, type ReasonItem } from './ReasonList';

test('"Well" is said only of current data', () => {
  const well: ReasonItem = { id: 'a', state: { label: 'Well', role: 'healthy' }, title: 'Nothing', evidence: [] };
  const unknown: ReasonItem = { ...well, state: { label: 'Not known', role: 'info' } };
  const age = (kind: 'old' | 'incomplete' | 'updating') => ({ kind, label: '', text: '' });
  expect(nothingWrong(undefined, well, unknown).state.label).toBe('Well');
  expect(nothingWrong(age('updating'), well, unknown)).toEqual({ ...well, state: { label: 'Updating', role: 'info' } });
  for (const kind of ['old', 'incomplete'] as const) expect(nothingWrong(age(kind), well, unknown)).toBe(unknown);
});
