import { Meter, MissingValue, Tree, type TreeNode } from '@omniviewdev/kit';
import { useCallback, useMemo } from 'react';

import { counted, formatCount, formatPercent, type Ratios } from '../ceph';
import { classesOf, fullLevel, LEVEL_WORDS, noUseWord, osdIsWell, osdState, searchNodes, usedPercent, type CrushModel, type CrushNode } from '../model/crush';
import { copiesOf, nodeWords, type Use } from './CrushMap';
import styles from './parts.module.css';

type Row = TreeNode & { readonly node: CrushNode; readonly children?: readonly Row[] };

const TONE = { nearfull: 'warning', backfillfull: 'error', full: 'error' } as const;

/** The state of a bucket: how many of its OSDs are not well. */
function bucketState(node: CrushNode): TreeNode['status'] {
  const ill = node.osds.filter((osd) => !osdIsWell(osd));
  if (ill.length === 0) return undefined;
  const down = ill.some((osd) => osd.exists && !osd.destroyed && !osd.up);
  return { role: down ? 'error' : 'attention', label: `${counted(ill.length, 'OSD')} below ${ill.length === 1 ? 'is' : 'are'} not up and in` };
}

function rowOf(node: CrushNode, ratios: Ratios | undefined, use: Use | undefined): Row {
  const spoken = nodeWords(node, ratios, use);
  if (node.osd !== undefined) {
    const state = osdState(node.osd);
    return { id: node.key, label: node.name, node, spoken, detail: state.role === 'healthy' ? undefined : state.label, status: state.role === 'progress' ? undefined : { role: state.role, label: state.label } };
  }
  return {
    id: node.key, label: node.name, node, spoken, detail: `${node.type === 'none' ? '' : `${node.type}, `}${counted(node.osds.length, 'OSD')}`, status: bucketState(node),
    ...(node.children.length === 0 ? {} : { children: node.children.map((child) => rowOf(child, ratios, use)) }),
  };
}

export type CrushTreeProps = {
  readonly model: CrushModel;
  readonly ratios: Ratios | undefined;
  readonly use: Use | undefined;
  readonly query: string;
  readonly open: ReadonlySet<string>;
  readonly onOpenChange: (open: ReadonlySet<string>) => void;
  readonly selected: string | undefined;
  readonly onSelect: (key: string) => void;
};

/** The hierarchy as rows: each bucket and OSD with its class, weight, use and placement groups, and, for a pool or a rule, whether it can be used and what is there. */
export function CrushTree({ model, ratios, use, query, open, onOpenChange, selected, onSelect }: CrushTreeProps) {
  const words = query.trim().toLowerCase();
  const found = useMemo(() => (words === '' ? undefined : searchNodes(model.roots, (node) => node.name.toLowerCase().includes(words) || node.osd?.class === words)), [model, words]);
  const rows = useMemo(() => (found?.nodes ?? model.roots).map((root) => rowOf(root, ratios, use)), [found, model, ratios, use]);
  // A search opens the way to each hit; what the person opened besides stays open.
  const shown = useMemo(() => (found === undefined ? open : new Set([...found.open, ...open])), [found, open]);
  const trailing = useCallback(
    ({ node }: Row) => {
      const percent = usedPercent(node);
      const level = fullLevel(percent, ratios);
      const pgs = node.osds.reduce<number | undefined>((sum, osd) => (sum === undefined || osd.pgs === undefined ? undefined : sum + osd.pgs), 0);
      const copies = copiesOf(node, use);
      const usable = use?.keys.has(node.key) === true;
      return (
        <span className={styles.treeCells} data-use={use === undefined ? undefined : ''}>
          <span className={styles.clip}>{classesOf(node).join(', ')}</span>
          <span className={styles.end}>{node.weight === undefined ? <MissingValue name="Weight" /> : node.weight.toFixed(node.weight < 100 ? 2 : 0)}</span>
          <span className={styles.usage}>
            {percent === undefined ? (
              <span className={styles.muted}>{noUseWord(node)}</span>
            ) : (
              <>
                <Meter label="Used" size="micro" max={100} parts={[{ value: percent, label: `Used ${formatPercent(percent)}${level === undefined ? '' : `, ${LEVEL_WORDS[level]}`}`, ...(level === undefined ? {} : { tone: TONE[level] }) }]} {...(ratios === undefined ? {} : { marks: [{ at: 100 * ratios.nearfull, label: `Near full at ${formatPercent(100 * ratios.nearfull)}` }] })} />
                <span className={styles.end}>{formatPercent(percent)}</span>
              </>
            )}
          </span>
          <span className={styles.end}>{pgs === undefined ? <MissingValue name="PG copies" reason={noUseWord(node)} /> : formatCount(pgs)}</span>
          {use === undefined ? null : <span className={usable ? undefined : styles.muted}>{copies === undefined ? (usable ? 'can use' : 'not used') : copies > 0 ? counted(copies, 'copy') : usable ? 'can use' : 'not used'}</span>}
        </span>
      );
    },
    [ratios, use],
  );
  return (
    <div className={styles.treePane}>
      <div className={styles.treeHead} data-use={use === undefined ? undefined : ''} aria-hidden="true">
        <span>Class</span>
        <span className={styles.end}>Weight</span>
        <span>Used</span>
        <span className={styles.end}>PG copies</span>
        {use === undefined ? null : <span>This rule</span>}
      </div>
      <div className={styles.treeRows}>
        <Tree
          label="CRUSH hierarchy"
          nodes={rows}
          open={shown}
          onOpenChange={onOpenChange}
          selected={selected}
          onSelect={onSelect}
          trailing={trailing}
        />
      </div>
    </div>
  );
}
