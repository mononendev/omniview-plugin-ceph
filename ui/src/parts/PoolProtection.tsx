import { CellView, DataTable, EmptyState, Link, SectionCard, Stack, type DataTableColumn } from '@omniviewdev/kit';
import { useMemo } from 'react';

import type { ClusterBody, PoolBody, PoolSurvival, Protection, Reliability, RuleBody, Survival } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { crushLink, shelvesLink, simulateLink } from '../links';
import { domainsOf } from '../model/crush';
import { domainWords, levelName, lossWords, poolUnknown, redundancyWords, spreadWords, worstWords, type PoolWarning } from '../model/protection';
import { ageOf } from '../model/freshness';
import { stoppedOf, type Stopped } from '../model/stopped';
import { Paused } from './Banner';
import { nothingWrong, notKnown, ReasonList, type ReasonItem } from './ReasonList';
import { answerWords, Trust } from './Shared';
import styles from './parts.module.css';

const levelColumns = (erasure: boolean, reliability: Reliability, configured: readonly string[], stopped: Stopped | undefined): ReadonlyArray<DataTableColumn<Protection>> => [
  { id: 'level', header: 'Level', fit: 'id', cell: (level) => `${levelName(level.name)}${configured.includes(level.name) ? ' (the rule asks for this)' : ''}` },
  { id: 'spread', header: 'Each PG is on', fit: 'fixed', width: 168, cell: (level) => spreadWords(level) },
  { id: 'loss', header: 'If the disks of one are lost', fit: 'fixed', width: stopped === undefined ? 210 : 268, cell: (level) => <CellView cell={{ kind: 'status', ...lossWords(level, reliability, stopped) }} /> },
  { id: 'worst', header: 'Worst case', fit: 'flex', cell: (level) => <CellView cell={{ kind: 'text', text: worstWords(level, erasure), tip: worstWords(level, erasure) }} /> },
  { id: 'simulate', header: 'Look further', fit: 'fixed', width: 108, cell: (level) => (level.worst_group === undefined ? '' : <Link to={/^osd\.\d+$/.test(level.worst_group) ? simulateLink({ osds: [Number(level.worst_group.slice(4))], mode: 'permanent' }) : simulateLink({ buckets: [level.worst_group], mode: 'permanent' })}>Simulate it</Link>) },
];

const WELL: ReasonItem = { id: 'none', state: { label: 'Well', role: 'healthy' }, title: 'Nothing that was read deserves a warning', evidence: [] };
const NOT_KNOWN: ReasonItem = { id: 'none', state: { label: 'Not known', role: 'info' }, title: 'No warning was found, but the data is old or not complete', evidence: [] };

export type PoolProtectionProps = { readonly pool: PoolBody; readonly rule: RuleBody | undefined; readonly survival: PoolSurvival | undefined; readonly answer: Answer<Survival>; readonly cluster: ClusterBody | undefined; readonly warnings: readonly PoolWarning[] };

/** What a pool is protected against: what is configured, what the place of its copies really gives on each level, and what deserves attention. */
export function PoolProtection({ pool, rule, survival, answer, cluster, warnings }: PoolProtectionProps) {
  const erasure = pool.type === 'erasure';
  const domains = useMemo(() => (rule === undefined ? [] : domainsOf(rule)), [rule]);
  const reliability = survival?.reliability ?? 'unverified';
  const said = answer.data?.io_stopped;
  const stopped = useMemo(() => stoppedOf(cluster?.flags, said), [cluster?.flags, said]);
  const columns = useMemo(() => levelColumns(erasure, reliability, domains, stopped), [erasure, reliability, domains, stopped]);
  const unknown = poolUnknown(pool, survival, rule, cluster?.ratios);
  const age = answer.data === undefined ? undefined : ageOf(answer.data.data, cluster);
  const found = warnings.map((warning): ReasonItem => ({ id: warning.code, state: warning.severity === 'warning' ? { label: 'Warning', role: 'attention' } : { label: 'Note', role: 'info' }, title: warning.title, text: warning.reason, evidence: [] }));
  const items = unknown.length > 0 ? [...found, notKnown(unknown)] : found.length > 0 ? found : [answer.data === undefined ? NOT_KNOWN : nothingWrong(age, WELL, NOT_KNOWN)];
  return (
    <Stack gap={12}>
      <Paused cluster={cluster} said={said} />
      <SectionCard title="Configured" pad>
        <p className={styles.prose}>
          {`${redundancyWords(pool)}. `}
          {rule === undefined ? 'Its rule was not read.' : <>Rule <Link to={crushLink({ rule: rule.name })}>{rule.name}</Link>{domains.length === 0 ? ' has no choose step. ' : ` spreads them over ${domainWords(domains)}. `}</>}
          <Link to={crushLink({ pool: pool.name })}>Show in the CRUSH map</Link>
        </p>
      </SectionCard>
      <SectionCard title="Real protection" meta="From where the copies are now">
        {survival === undefined ? (
          <EmptyState compact icon={answer.state === 'failed' ? 'octagon-x' : 'loader'} title={answer.state === 'failed' ? 'It could not be computed' : 'Computing the protection'} hint={answer.state === 'failed' ? answerWords(answer, 'The pool does not exist any more.') : undefined} {...(answer.state === 'failed' ? { action: { label: 'Retry', onSelect: answer.retry } } : {})} />
        ) : survival.error !== undefined ? (
          <EmptyState compact icon="circle-help" title="It cannot be computed" hint={survival.error} />
        ) : (
          <>
            <DataTable label="Protection by level" rows={survival.protections} getRowKey={(level) => `${level.kind}-${level.name}`} columns={columns} maxHeight={360} />
            <div className={styles.pad}>
              {answer.data === undefined ? null : <Trust check={answer.data.check} data={answer.data.data} cluster={cluster} />}
              <p className={`${styles.prose} ${styles.muted}`}>
                A server that fails is not the same as lost disks: I/O to its placement groups stops until its OSDs run again, and no data is lost. CRUSH does not know which disks share a shelf: <Link to={shelvesLink()}>Shelves</Link> shows
                where each disk is, and the <Link to={simulateLink({ mode: 'permanent' })}>failure simulator</Link> takes a shelf as one failure.
              </p>
            </div>
          </>
        )}
      </SectionCard>
      <SectionCard title="Warnings" count={warnings.length}>
        <ReasonList
          label={`Warnings of ${pool.name}`}
          items={items}
        />
      </SectionCard>
    </Stack>
  );
}
