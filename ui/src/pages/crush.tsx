import { Button, EmptyState, Link, Notice, PageHeader, SearchField, SectionCard, SegmentedControl, Select, Stack, Status, ViewFrame, type SelectOption } from '@omniviewdev/kit';
import type { CustomPageContextV1, CustomPageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import { useMemo, useState } from 'react';

import { counted, formatBytes, formatPercent, type Location, type PoolBody, type PoolPlacement, type Ratios, type ClusterBody, type RuleBody, type Survival } from '../ceph';
import { useAnswer, type Answer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useCrush } from '../data/useCrush';
import { useRecords } from '../data/useRecords';
import { ACTIONS, CRUSH_PAGE, POOL_TYPE } from '../ids';
import { osdLink, poolLink, simulateLink } from '../links';
import { distinctOf, domainsOf, fullLevel, LEVEL_WORDS, noUseWord, osdState, reachOf, startOpen, stepWords, usedPercent, type CrushModel, type CrushNode } from '../model/crush';
import type { Measure } from '../model/map';
import { levelName, lossWords, redundancyWords, spreadSentence, worstWords } from '../model/protection';
import { stoppedOf } from '../model/stopped';
import { Banner, Paused } from '../parts/Banner';
import { NotOpen } from '../parts/NotOpen';
import { CrushMap, MapKey, type Use } from '../parts/CrushMap';
import { CrushTree } from '../parts/CrushTree';
import styles from '../parts/parts.module.css';
import { PlacementPath } from '../parts/PlacementPath';
import { Answered, Pairs, Trust } from '../parts/Shared';
import { PLUGIN_NAME, TILE } from '../plugin';

const TITLE = 'CRUSH map';

/** The id of a placement group, as Ceph writes it: the pool, a dot, and a number in hexadecimal. */
const PG_ID = /^\d+\.[0-9a-f]+$/;

/** What is looked up. The name of an object is kept in the page and never in its address: it can say what a person stores. */
type Lookup = { readonly kind: 'pg'; readonly pg: string } | { readonly kind: 'object'; readonly pool: string; readonly name: string };

/** The rules that can put data on a node, with the pools that use them. */
function usersOf(node: CrushNode, model: CrushModel, rules: readonly RuleBody[], pools: readonly PoolBody[]): readonly PoolBody[] {
  const using = new Set(rules.filter((rule) => reachOf(rule, model).keys.has(node.key)).map((rule) => rule.id));
  return pools.filter((pool) => using.has(pool.crush_rule));
}

function NodeCard({ node, model, rules, pools, ratios }: { readonly node: CrushNode; readonly model: CrushModel; readonly rules: readonly RuleBody[]; readonly pools: readonly PoolBody[]; readonly ratios: Ratios | undefined }) {
  const users = useMemo(() => usersOf(node, model, rules, pools), [node, model, rules, pools]);
  const percent = usedPercent(node);
  const level = fullLevel(percent, ratios);
  const { osd } = node;
  const state = osd === undefined ? undefined : osdState(osd);
  const up = node.osds.filter((candidate) => candidate.up && candidate.exists).length;
  const into = node.osds.filter((candidate) => candidate.in && candidate.exists).length;
  const partial = node.measured > 0 && node.measured < node.osds.length;
  return (
    <SectionCard title={node.name} meta={osd === undefined ? node.type : `OSD${osd.class === undefined ? '' : `, ${osd.class}`}`} pad>
      <div className={styles.pane}>
        <Pairs
          rows={[
            ...(state === undefined || state.role === 'progress' ? [{ label: 'OSDs', value: `${counted(node.osds.length, 'OSD')}: ${up} up, ${into} in` }] : [{ label: 'State', value: <Status role={state.role}>{state.label}</Status> }]),
            ...(node.path.length === 0 ? [] : [{ label: 'Place', value: node.path.join(' › ') }]),
            { label: 'CRUSH weight', value: node.weight === undefined ? undefined : `${node.weight.toFixed(2)} TiB` },
            { label: 'Used', value: percent === undefined ? noUseWord(node) : `${formatPercent(percent)} of ${formatBytes(node.kb * 1024)}${level === undefined ? '' : `, ${LEVEL_WORDS[level]}`}${partial ? ` (${node.measured} of ${node.osds.length} OSDs report it)` : ''}` },
            ...(node.osds.every((candidate) => candidate.pgs !== undefined) && node.osds.length > 0 ? [{ label: osd === undefined ? 'Copies of PGs' : 'PGs', value: String(node.osds.reduce((sum, candidate) => sum + (candidate.pgs ?? 0), 0)) }] : []),
            {
              label: 'Pools that can use it',
              value: users.length === 0 ? 'None' : <span className={styles.subjects}>{users.map((pool) => <Link key={pool.id} to={poolLink(pool.name)}>{pool.name}</Link>)}</span>,
            },
          ]}
        />
        <div className={styles.subjects}>
          {osd === undefined ? null : <Link to={osdLink(osd.id)}>Explain this OSD</Link>}
          {node.bucket === undefined && osd === undefined ? null : <Link to={simulateLink(osd === undefined ? { buckets: [node.name], mode: 'outage' } : { osds: [osd.id], mode: 'outage' })}>Simulate its failure</Link>}
        </div>
      </div>
    </SectionCard>
  );
}

function UseCard({ pool, rule, model, placement, survival, pools, cluster }: { readonly cluster: ClusterBody | undefined; readonly pool: PoolBody | undefined; readonly rule: RuleBody; readonly model: CrushModel; readonly placement: Answer<PoolPlacement>; readonly survival: Answer<Survival>; readonly pools: readonly PoolBody[] }) {
  const reach = useMemo(() => reachOf(rule, model), [rule, model]);
  const domains = domainsOf(rule);
  const levels = model.types.filter((type) => type !== 'root');
  const holds = placement.data?.osds.map((share) => share.osd) ?? [];
  const across = (osds: Iterable<number>): string => {
    const list = [...osds];
    return [counted(list.length, 'OSD'), ...levels.map((type) => counted(distinctOf(model, list, type), type)).filter((words) => !words.startsWith('0 '))].join(', ');
  };
  const stopped = stoppedOf(cluster?.flags, survival.data?.io_stopped);
  const outside = holds.filter((osd) => !reach.osds.has(osd));
  const row = pool === undefined ? undefined : survival.data?.pools.find((candidate) => candidate.pool === pool.id);
  return (
    <SectionCard title={pool === undefined ? `Rule ${rule.name}` : `Pool ${pool.name}`} meta={pool === undefined ? rule.type : redundancyWords(pool)} pad>
      <div className={styles.pane}>
        <Pairs
          rows={[
            ...(pool === undefined ? [{ label: 'Used by', value: pools.filter((candidate) => candidate.crush_rule === rule.id).length === 0 ? 'No pool' : <span className={styles.subjects}>{pools.filter((candidate) => candidate.crush_rule === rule.id).map((candidate) => <Link key={candidate.id} to={poolLink(candidate.name)}>{candidate.name}</Link>)}</span> }] : [{ label: 'Rule', value: rule.name }]),
            { label: 'Failure domain', value: domains.length === 0 ? 'None: the rule has no choose step' : domains.filter((domain, i) => domain !== domains[i - 1]).map(levelName).join(', then ') },
            { label: 'Can use', value: across(reach.osds) },
            ...(pool === undefined ? [] : [{ label: 'Copies are on', value: placement.data === undefined ? (placement.state === 'failed' ? 'Not known' : 'Reading') : placement.data.truncated ? counted(placement.data.total_osds, 'OSD') : across(holds) }]),
          ]}
        />
        {reach.missing.length === 0 ? null : <Notice tone="warning">{`The rule starts at ${reach.missing.join(', ')}, which the CRUSH map does not have.`}</Notice>}
        {outside.length === 0 ? null : <Notice tone="info">{`${counted(outside.length, 'OSD')} that the rule does not use ${outside.length === 1 ? 'holds' : 'hold'} copies: the data still has to move.`}</Notice>}
        <ul className={styles.evidence} aria-label="Steps of the rule">
          {rule.steps.map((step, i) => (
            <li key={`${i}-${step}`}>{stepWords(step)}</li>
          ))}
        </ul>
        {pool === undefined ? null : row === undefined ? (
          <Answered answer={survival} cluster={cluster} what="What the pool survives">{() => null}</Answered>
        ) : row.error !== undefined ? (
          <Notice tone="warning">{`What the pool survives cannot be computed: ${row.error}.`}</Notice>
        ) : (
          <ul className={styles.copyList} aria-label="What the pool survives">
            {row.protections.map((level) => {
              const loss = lossWords(level, row.reliability, stopped);
              return (
                <li key={level.name} className={styles.copyRow}>
                  <span className={styles.copyHead}>
                    <span>{`The disks of one ${levelName(level.name)} lost`}</span>
                    {loss.role === 'progress' ? null : <Status role={loss.role}>{loss.label}</Status>}
                  </span>
                  <span className={styles.muted}>{level.error ?? `${spreadSentence(level)}${worstWords(level, pool.type === 'erasure')}.`}</span>
                </li>
              );
            })}
          </ul>
        )}
        {row === undefined || row.error !== undefined || survival.data === undefined ? null : <Trust check={survival.data.check} data={survival.data.data} cluster={cluster} />}
      </div>
    </SectionCard>
  );
}

function CrushPage({ context }: { readonly context: CustomPageContextV1 }) {
  const { plugin, route, setParams } = context;
  const { params } = route;
  const { cluster, connection, trouble } = useCluster(plugin, route.connection);
  const crush = useCrush(connection);
  const poolBodies = useRecords<PoolBody>(connection, POOL_TYPE).bodies;
  const pools = useMemo(() => [...poolBodies].sort((a, b) => a.name.localeCompare(b.name)), [poolBodies]);
  const [view, setView] = useState<'tree' | 'map'>('tree');
  const [measure, setMeasure] = useState<Measure>('capacity');
  const [query, setQuery] = useState('');
  const [wanted, setWanted] = useState(params.pg ?? '');
  const [object, setObject] = useState<Lookup | undefined>(undefined);
  const [opened, setOpened] = useState<ReadonlySet<string> | undefined>(undefined);
  const { model, rules } = crush;
  const paused = stoppedOf(cluster?.flags) !== undefined;

  const change = (next: Readonly<Record<string, string | undefined>>) => setParams(Object.fromEntries(Object.entries({ ...params, ...next }).filter((entry): entry is [string, string] => entry[1] !== undefined && entry[1] !== '')));

  // ---- where a placement group or an object is ----
  const lookup: Lookup | undefined = params.pg !== undefined && params.pg !== '' ? { kind: 'pg', pg: params.pg } : object;
  const byPG = useAnswer<Location>(connection, ACTIONS.locatePG, lookup?.kind === 'pg' ? { pg: lookup.pg } : undefined);
  const byName = useAnswer<Location>(connection, ACTIONS.locateObject, lookup?.kind === 'object' ? { pool: lookup.pool, name: lookup.name } : undefined);
  const located = lookup?.kind === 'pg' ? byPG : byName;
  const place = lookup === undefined ? undefined : located.data;

  // ---- what a pool or a rule uses ----
  const pool = pools.find((candidate) => candidate.name === (place?.pool_name ?? params.pool));
  const rule = pool === undefined ? rules.find((candidate) => candidate.name === params.rule) : rules.find((candidate) => candidate.id === pool.crush_rule);
  const placement = useAnswer<PoolPlacement>(connection, ACTIONS.poolPlacement, pool === undefined || place !== undefined ? undefined : { pool: pool.name });
  const survival = useAnswer<Survival>(connection, ACTIONS.survival, pool === undefined ? undefined : { pool: pool.name });
  const use = useMemo<Use | undefined>(() => {
    if (model === undefined || rule === undefined) return undefined;
    const { keys } = reachOf(rule, model);
    if (place !== undefined) return { keys, copies: new Map(place.acting.map((copy) => [copy.osd, 1])) };
    if (pool === undefined) return { keys, copies: undefined };
    return { keys, copies: placement.data === undefined || placement.data.truncated ? undefined : new Map(placement.data.osds.map((share) => [share.osd, share.pgs])) };
  }, [model, rule, pool, place, placement.data]);

  const selected = useMemo(() => {
    if (model === undefined || params.select === undefined) return undefined;
    const osd = /^osd\.(\d+)$/.exec(params.select);
    return osd === null ? model.bucketByName.get(params.select) : model.osdById.get(Number(osd[1]));
  }, [model, params.select]);
  // The way to what is selected, and to the copies of what was looked up, is open whatever the person closed before.
  const open = useMemo(() => {
    if (model === undefined) return new Set<string>();
    if (opened !== undefined) return opened;
    // The answer of a lookup is a few OSDs: only the way to them is open, so that they are seen together.
    const start = place === undefined ? new Set(startOpen(model)) : new Set<string>();
    const reveal = (node: CrushNode | undefined) => {
      for (const name of node?.path ?? []) {
        const above = model.bucketByName.get(name);
        if (above !== undefined) start.add(above.key);
      }
    };
    reveal(selected);
    for (const copy of [...(place?.crush ?? []), ...(place?.acting ?? [])]) reveal(model.osdById.get(copy.osd));
    return start;
  }, [model, opened, selected, place]);

  const select = (key: string) => {
    const node = model?.byKey.get(key);
    if (node === undefined || (node.bucket === undefined && node.osd === undefined)) return;
    setOpened(open);
    change({ select: node.name });
  };
  const options = useMemo<readonly SelectOption[]>(
    () => [
      { value: '', label: 'All OSDs' },
      ...pools.map((candidate) => ({ value: `pool:${candidate.name}`, label: candidate.name, group: 'Pools' })),
      ...rules.map((candidate) => ({ value: `rule:${candidate.name}`, label: candidate.name, group: 'Rules' })),
    ],
    [pools, rules],
  );
  const chosen = pool !== undefined ? `pool:${pool.name}` : rule !== undefined ? `rule:${rule.name}` : '';
  const choose = (value: string) => {
    setObject(undefined);
    setWanted('');
    const at = value.indexOf(':');
    change({ pg: undefined, pool: value.startsWith('pool:') ? value.slice(at + 1) : undefined, rule: value.startsWith('rule:') ? value.slice(at + 1) : undefined });
  };
  const text = wanted.trim();
  const isPG = PG_ID.test(text);
  const find = () => {
    if (text === '') return;
    setOpened(undefined);
    if (isPG) {
      setObject(undefined);
      change({ pg: text, rule: undefined });
    } else if (pool !== undefined) {
      change({ pg: undefined, pool: pool.name, rule: undefined });
      setObject({ kind: 'object', pool: pool.name, name: wanted });
    }
  };
  const clear = () => {
    setObject(undefined);
    setWanted('');
    change({ pg: undefined });
  };

  let body;
  if (connection.status === 'failed' && model === undefined) {
    body = <NotOpen connection={connection} openPage={context.openPage} />;
  } else if (crush.failure !== undefined && model === undefined) {
    body = <EmptyState icon="octagon-x" title={trouble?.kind === 'mismatch' ? 'Nothing is shown' : 'The CRUSH map could not be read'} hint={trouble?.kind === 'mismatch' ? undefined : crush.failure} action={{ label: 'Retry', onSelect: crush.retry }} />;
  } else if (model === undefined) {
    body = <EmptyState icon="loader" title="Reading the CRUSH map" />;
  } else if (model.roots.length === 0) {
    body = <EmptyState icon="network" title="The CRUSH map has no bucket" hint="A cluster has a hierarchy once it has an OSD." />;
  } else {
    body = (
      <div className={styles.split}>
        <div className={styles.pane}>
          <div className={`${styles.grow} ${view === 'tree' ? styles.box : ''}`}>
            {view === 'tree' ? (
              <CrushTree model={model} ratios={cluster?.ratios} use={use} query={query} open={open} onOpenChange={setOpened} selected={selected?.key} onSelect={select} />
            ) : (
              <CrushMap label={measure === 'capacity' ? 'OSDs by capacity' : 'OSDs by CRUSH weight'} roots={model.roots} measure={measure} ratios={cluster?.ratios} use={use} selected={selected?.key} onSelect={select} />
            )}
          </div>
          {view === 'map' ? <MapKey use={use !== undefined} /> : null}
        </div>
        <div className={styles.scroll}>
          {lookup === undefined ? null : (
            <SectionCard title={place === undefined ? (lookup.kind === 'pg' ? `Placement group ${lookup.pg}` : 'Object') : lookup.kind === 'pg' ? `Placement group ${place.pg}` : `Object in ${place.pg}`} pad actions={<Button size="row" variant="ghost" onClick={clear}>Clear</Button>}>
              <Answered answer={located} cluster={cluster} what="The place" notFound={lookup.kind === 'pg' ? `No pool has a placement group ${lookup.pg}.` : 'The pool does not exist any more.'}>
                {(data) => <PlacementPath location={data} object={lookup.kind === 'object'} pool={pool} rule={rule} model={model} />}
              </Answered>
            </SectionCard>
          )}
          {selected === undefined ? null : <NodeCard node={selected} model={model} rules={rules} pools={pools} ratios={cluster?.ratios} />}
          {rule === undefined || lookup !== undefined ? null : <UseCard pool={pool} rule={rule} model={model} placement={placement} survival={survival} pools={pools} cluster={cluster} />}
          {lookup === undefined && selected === undefined && rule === undefined ? (
            <EmptyState compact icon="mouse-pointer-click" title="Choose what to look at" hint="Select a bucket or an OSD. Choose a pool or a rule to see which OSDs it can use and where its copies are. Find a placement group or an object to see each step to its OSDs." />
          ) : null}
        </div>
      </div>
    );
  }

  return (
    <ViewFrame
      label="CRUSH map content"
      fill
      header={
        <>
          <PageHeader title={TITLE} subtitle={connection.name ?? PLUGIN_NAME} tile={{ icon: 'network', tone: TILE.tone }} facts={model === undefined ? [] : [{ text: counted(model.osdById.size, 'OSD') }, { text: counted(rules.length, 'rule') }]} />
          <div className={styles.toolbar} role="group" aria-label="CRUSH map tools">
            <SegmentedControl label="Show the hierarchy as" value={view} onValueChange={setView} options={[{ value: 'tree', label: 'Tree', icon: 'list' }, { value: 'map', label: 'Map', icon: 'layout-grid' }]} />
            <Select label="Pool or rule" value={chosen} onValueChange={choose} options={options} />
            {view === 'tree' ? (
              <div className={styles.field}>
                <SearchField label="Filter by name or class" placeholder="Filter by name or class" value={query} onValueChange={setQuery} />
              </div>
            ) : (
              <SegmentedControl label="Area" value={measure} onValueChange={setMeasure} options={[{ value: 'capacity', label: 'Capacity' }, { value: 'weight', label: 'CRUSH weight' }]} />
            )}
            <div className={styles.field}>
              <SearchField label="Find a placement group or an object" placeholder={pool === undefined ? 'PG id, or choose a pool first' : `PG id, or object in ${pool.name}`} value={wanted} onValueChange={setWanted} onSubmit={find} />
            </div>
            <Button onClick={find} {...(text === '' ? { disabledReason: 'Type a placement group id, such as 3.1f, or the name of an object.' } : !isPG && pool === undefined ? { disabledReason: 'An object is found in a pool: choose the pool first.' } : {})}>
              Find
            </Button>
          </div>
        </>
      }
    >
      <div className={trouble === undefined && !paused ? styles.container : `${styles.container} ${styles.bannered}`}>{trouble === undefined && !paused ? null : <Stack gap={8}><Paused cluster={cluster} /><Banner trouble={trouble} /></Stack>}{body}</div>
    </ViewFrame>
  );
}

/** The CRUSH hierarchy: what the cluster is made of, what each pool and rule uses of it, and the way to each copy. */
export const crushPage = { kind: 'custom', scope: 'connection', title: TITLE, icon: 'network', layout: 'frame', Body: CrushPage } satisfies CustomPageV1;

export { CRUSH_PAGE };
