import { SectionCard, Stack } from '@omniviewdev/kit';

import { formatPercent, type ClusterBody, type OSDExplanation } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { ageOf } from '../model/freshness';
import { ActionList } from './ActionList';
import { nothingWrong, ReasonList, sentence, type ReasonItem } from './ReasonList';
import { Answered } from './Shared';
import styles from './parts.module.css';

const FULL: Readonly<Record<string, ReasonItem['state']>> = {
  full: { label: 'Full', role: 'error' },
  backfillfull: { label: 'Too full', role: 'error' },
  nearfull: { label: 'Near full', role: 'attention' },
  overfull: { label: 'Uneven', role: 'attention' },
  underfull: { label: 'Uneven', role: 'info' },
};
const FULL_TITLES: Readonly<Record<string, string>> = {
  full: 'writes to its placement groups stop',
  backfillfull: 'it takes no more data from recovery',
  nearfull: 'it is above the near full ratio',
  overfull: 'more than the mean of its class',
  underfull: 'less than the mean of its class',
};
const WHY: Readonly<Record<string, ReasonItem['state']>> = {
  down: { label: 'Down', role: 'error' },
  out: { label: 'Out', role: 'attention' },
  slow: { label: 'Slow', role: 'attention' },
  crash: { label: 'Crash', role: 'attention' },
  device: { label: 'Device', role: 'attention' },
  destroyed: { label: 'Gone', role: 'stopped' },
  missing: { label: 'Gone', role: 'stopped' },
};

/** Why the OSD is down, out, slow or full, each with what shows it. */
export function reasonsOf(explanation: Pick<OSDExplanation, 'why' | 'findings'>): readonly ReasonItem[] {
  return [
    ...explanation.why.map((reason, i): ReasonItem => ({ id: `why-${i}`, state: WHY[reason.code] ?? { label: 'Note', role: 'info' }, title: sentence(reason.text), evidence: reason.evidence })),
    ...explanation.findings.map((finding, i): ReasonItem => ({
      id: `full-${i}`, state: FULL[finding.kind] ?? { label: 'Note', role: 'info' }, title: `${formatPercent(finding.utilization)} used: ${FULL_TITLES[finding.kind] ?? finding.kind}`,
      evidence: finding.reasons.map((reason) => sentence(reason.text)),
    })),
  ];
}

const WELL: ReasonItem = {
  id: 'well', state: { label: 'Well', role: 'healthy' }, title: 'Nothing that was read shows a problem', text: 'It is up and in, not near full, and no health check names it. This release does not read the latency of single OSDs, so a slow disk shows only when Ceph raises a check.', evidence: [],
};

const NOT_KNOWN: ReasonItem = { id: 'unknown', state: { label: 'Not known', role: 'info' }, title: 'No problem was found, but the data is old or not complete', evidence: [] };

/** The parts that an explanation is made from. */
const EXPLAINED_BY = ['status', 'health', 'osdmap', 'usage', 'pgs', 'devices', 'crashes'] as const;

/** Why an OSD is in its state, and what to do about it. */
export function OSDExplain({ name, answer, cluster }: { readonly name: string; readonly answer: Answer<OSDExplanation>; readonly cluster: ClusterBody | undefined }) {
  return (
    <Answered answer={answer} cluster={cluster} what="The explanation" notFound="This cluster has no such OSD.">
      {(data) => {
        const reasons = reasonsOf(data);
        return (
          <Stack gap={12}>
            <SectionCard title="Why it is in this state" {...(reasons.length === 0 ? {} : { count: reasons.length })}>
              <ReasonList label={`Why ${name} is in this state`} items={reasons.length > 0 ? reasons : [nothingWrong(ageOf(data.data, cluster, EXPLAINED_BY), WELL, NOT_KNOWN)]} />
            </SectionCard>
            <SectionCard title="Next actions" count={data.actions.length} meta="Commands are text to copy; nothing here changes the cluster">
              {data.actions.length === 0 ? <div className={styles.pad}>No next action names this OSD.</div> : <ActionList label={`Next actions for ${name}`} actions={data.actions} />}
            </SectionCard>
          </Stack>
        );
      }}
    </Answered>
  );
}
