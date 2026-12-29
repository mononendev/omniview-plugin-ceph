import { Notice, SectionCard, Stack, Status } from '@omniviewdev/kit';

import { formatPercent, type ClusterBody, type OSDExplanation, type Shelves } from '../ceph';
import type { Answer } from '../data/useAnswer';
import { ageOf, isWaiting, lackingOf, partOf } from '../model/freshness';
import { isAged } from '../model/pull';
import { isCause, lookTold, namesOf } from '../model/shelves';
import { ActionList } from './ActionList';
import { nothingWrong, notKnown, ReasonList, sentence, type ReasonItem } from './ReasonList';
import { AskCeph, PullVerdict } from './PullVerdict';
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

/** What the good verdict on an OSD rests on besides the OSD map: the parts, what it says when they are read, and what is not known when they are not. */
const RESTS_ON = [
  { parts: ['usage'], good: 'not near full', unknown: 'how full it is' },
  { parts: ['status', 'health'], good: 'named by no health check', unknown: 'whether a health check names it' },
  { parts: ['crashes'], good: 'in no crash report', unknown: 'whether it crashed' },
] as const;

/** What was found of an OSD, with what is not known. Without a finding it is well only when everything was read that this rests on. */
export function verdictOf(data: OSDExplanation, cluster: ClusterBody | undefined): readonly ReasonItem[] {
  const reasons = reasonsOf(data);
  const known = RESTS_ON.filter(({ parts }) => lackingOf(cluster, parts).length === 0 && (parts[0] !== 'usage' || data.osd.utilization !== undefined || !data.osd.exists));
  const unknown = RESTS_ON.filter((claim) => !known.includes(claim)).map((claim) => claim.unknown);
  if (reasons.length > 0) return unknown.length === 0 ? reasons : [...reasons, notKnown(unknown)];
  const text = `It is ${['up and in', ...known.map((claim) => claim.good)].join(', ')}.`;
  const age = ageOf(data.data, cluster);
  if (unknown.length > 0 && age?.kind !== 'old') return [notKnown(unknown, text)];
  const well: ReasonItem = {
    id: 'well', state: { label: 'Well', role: 'healthy' }, title: 'Nothing that was read shows a problem', text: `${text} This release does not read the latency of single OSDs, so a slow disk shows only when Ceph raises a check.`, evidence: [],
  };
  return [nothingWrong(age, well, NOT_KNOWN)];
}

const NOT_KNOWN: ReasonItem = { id: 'unknown', state: { label: 'Not known', role: 'info' }, title: 'No problem was found, but the data is old or not complete', evidence: [] };

/** What a pull of the disk of the OSD does to the data: all OSDs on that disk stop with it. */
function PullCard({ osd, answer, cluster }: { readonly osd: OSDExplanation['osd']; readonly answer: Answer<Shelves>; readonly cluster: ClusterBody | undefined }) {
  const { data } = answer;
  const pull = data?.osds.find((place) => place.id === osd.id)?.pull;
  // The slot knows the state of the others on the disk.
  const on = data?.shelves.flatMap((shelf) => shelf.slots ?? []).find((slot) => slot.osds.some((user) => user.id === osd.id && user.role === 'data'))?.osds ?? [osd];
  // Before the OSD map is there, the question fails only for now.
  if (data === undefined && (answer.state !== 'failed' || (answer.code === 'UNAVAILABLE' && isWaiting(partOf(cluster, 'osdmap'))))) return <SectionCard title="If its disk is pulled" pad><Status role="progress">Reading what is on its disk</Status></SectionCard>;
  const facts = { aged: isAged(answer, cluster), flags: cluster?.flags ?? [], osds: on };
  const cause = data?.look.find((look) => look.why === 'db_down' && look.osds.some((user) => user.id === osd.id));
  const others = (pull?.osds ?? []).filter((id) => id !== osd.id);
  return (
    <SectionCard title="If its disk is pulled" pad>
      <Stack gap={8}>
        {cause === undefined ? null : <Notice tone="warning">{isCause(cause) ? `Look at its DB drive first (${lookTold(cause).where}): every OSD that uses it is down, so that drive may have failed, not this disk.` : `Look at its DB drive too (${lookTold(cause).where}): that drive or this disk may have failed.`}</Notice>}
        <PullVerdict pull={pull} facts={facts} />
        {others.length === 0 ? null : <p className={styles.prose}>{`${namesOf(others)} also ${others.length === 1 ? 'needs' : 'need'} this disk.`}</p>}
        <AskCeph pull={pull} facts={facts} />
      </Stack>
    </SectionCard>
  );
}

/** Why an OSD is in its state, and what to do about it. */
export function OSDExplain({ name, answer, cluster, shelves }: { readonly name: string; readonly answer: Answer<OSDExplanation>; readonly cluster: ClusterBody | undefined; readonly shelves?: Answer<Shelves> | undefined }) {
  return (
    <Answered answer={answer} cluster={cluster} what="The explanation" notFound="This cluster has no such OSD.">
      {(data) => {
        const items = verdictOf(data, cluster);
        const found = reasonsOf(data).length;
        const lacking = lackingOf(cluster, ['status', 'health', 'osdmap', 'usage', 'pgs']).length > 0;
        return (
          <Stack gap={12}>
            <SectionCard title="Why it is in this state" {...(found === 0 ? {} : { count: found })}>
              <ReasonList label={`Why ${name} is in this state`} items={items} />
            </SectionCard>
            {shelves === undefined ? null : <PullCard osd={data.osd} answer={shelves} cluster={cluster} />}
            <SectionCard title="Next actions" count={data.actions.length} meta="Commands are text to copy; nothing here changes the cluster">
              {data.actions.length === 0 ? <div className={styles.pad}>{lacking ? 'No next action names this OSD in what was read. Not everything was.' : 'No next action names this OSD.'}</div> : <ActionList label={`Next actions for ${name}`} actions={data.actions} />}
            </SectionCard>
          </Stack>
        );
      }}
    </Answered>
  );
}
