import { Link, Status } from '@omniviewdev/kit';

import { counted, NO_OSD, type Copy, type Location, type PoolBody, type RuleBody } from '../ceph';
import { crushLink, osdLink, poolLink } from '../links';
import { ancestorOf, domainsOf, osdState, stepWords, type CrushModel } from '../model/crush';
import { doubtWords, levelName, redundancyWords } from '../model/protection';
import styles from './parts.module.css';

const same = (a: readonly Copy[], b: readonly Copy[]): boolean => a.length === b.length && a.every((copy, i) => copy.osd === b[i]!.osd);
const setWords = (copies: readonly Copy[]): string => (copies.length === 0 ? 'no OSD' : copies.map((copy) => (copy.osd === NO_OSD ? 'none' : `osd.${copy.osd}`)).join(', '));

function CopyRow({ copy, erasure, model }: { readonly copy: Copy; readonly erasure: boolean; readonly model: CrushModel }) {
  const what = `${erasure ? 'Chunk' : 'Copy'} ${erasure ? copy.position : copy.position + 1}`;
  if (copy.osd === NO_OSD) {
    return (
      <li className={styles.copyRow}>
        <span className={styles.copyHead}>
          <span>{what}</span>
          <Status role="error">missing</Status>
        </span>
      </li>
    );
  }
  const node = model.osdById.get(copy.osd);
  const state = node?.osd === undefined ? undefined : osdState(node.osd);
  return (
    <li className={styles.copyRow}>
      <span className={styles.copyHead}>
        <span>
          {what}: <Link to={osdLink(copy.osd)}>{`osd.${copy.osd}`}</Link>
          {copy.primary ? ' (primary)' : ''}
        </span>
        {state === undefined || state.role === 'progress' ? null : <Status role={state.role}>{state.label}</Status>}
      </span>
      <span className={styles.muted}>{(node?.path ?? [...copy.path].reverse()).join(' › ')}</span>
    </li>
  );
}

/** Why two sets of a placement group differ, in the words of what makes them differ. */
function differences(location: Location, model: CrushModel): readonly string[] {
  const out: string[] = [];
  if (!same(location.crush, location.up)) {
    const lost = location.crush.filter((copy) => copy.osd !== NO_OSD && model.osdById.get(copy.osd)?.osd?.up === false).map((copy) => `osd.${copy.osd}`);
    const added = location.up.filter((copy) => copy.osd !== NO_OSD && !location.crush.some((other) => other.osd === copy.osd)).map((copy) => `osd.${copy.osd}`);
    if (lost.length > 0) out.push(`${lost.join(', ')} ${lost.length === 1 ? 'is' : 'are'} down and left out.`);
    if (added.length > 0) out.push(`An exception in the OSD map (upmap), usually from the balancer, puts data on ${added.join(', ')}.`);
    if (lost.length === 0 && added.length === 0) out.push('The order of the OSDs differs from the choice of the rule.');
  }
  if (!same(location.up, location.acting)) out.push(`The data is not where it should be yet: until it has moved, ${setWords(location.acting)} serve it in place of ${setWords(location.up)}.`);
  return out;
}

export type PlacementPathProps = {
  readonly location: Location;
  /** The question was an object: the first step says how its name gives the placement group. */
  readonly object: boolean;
  readonly pool: PoolBody | undefined;
  readonly rule: RuleBody | undefined;
  readonly model: CrushModel;
};

/** How Ceph finds the place of an object or a placement group, step by step. */
export function PlacementPath({ location, object, pool, rule, model }: PlacementPathProps) {
  const erasure = pool?.type === 'erasure';
  const domain = rule === undefined ? undefined : domainsOf(rule)[0];
  const held = location.acting.filter((copy) => copy.osd !== NO_OSD);
  const groups = (type: string): number => new Set(held.map((copy) => ancestorOf(model, copy.osd, type) ?? `osd.${copy.osd}`)).size;
  const notes = differences(location, model);
  const doubt = doubtWords(location.reliability);
  return (
    <ol className={styles.steps}>
      {object ? (
        <li className={styles.step}>
          <div className={styles.stepBody}>
            <span className={styles.stepTitle}>The name gives the placement group</span>
            <span>
              {`A hash of the object name gives ${location.pg}${pool === undefined ? '' : `, one of the ${counted(pool.pg_num, 'placement group')} of ${location.pool_name}`}. The object does not have to exist.`}
            </span>
          </div>
        </li>
      ) : null}
      <li className={styles.step}>
        <div className={styles.stepBody}>
          <span className={styles.stepTitle}>The pool gives the rule</span>
          <span>
            <Link to={poolLink(location.pool_name)}>{location.pool_name}</Link>
            {`${pool === undefined ? '' : `: ${redundancyWords(pool)}`}. `}
            {rule === undefined ? 'Its rule could not be read.' : <>Rule <Link to={crushLink({ rule: rule.name })}>{rule.name}</Link>.</>}
          </span>
        </div>
      </li>
      {rule === undefined ? null : (
        <li className={styles.step}>
          <div className={styles.stepBody}>
            <span className={styles.stepTitle}>The rule walks the hierarchy</span>
            <ul className={styles.evidence}>
              {rule.steps.map((step, i) => (
                <li key={`${i}-${step}`}>{stepWords(step)}</li>
              ))}
            </ul>
            <span>{`It chooses ${setWords(location.crush)}.`}</span>
          </div>
        </li>
      )}
      {notes.length === 0 ? null : (
        <li className={styles.step}>
          <div className={styles.stepBody}>
            <span className={styles.stepTitle}>The cluster changes the choice</span>
            {notes.map((note) => (
              <span key={note}>{note}</span>
            ))}
          </div>
        </li>
      )}
      <li className={styles.step}>
        <div className={styles.stepBody}>
          <span className={styles.stepTitle}>The data is here now</span>
          <span>
            {counted(held.length, erasure ? 'chunk' : 'copy')}
            {[...new Set(['host', ...(domain === undefined || domain === 'osd' ? [] : [domain])])].filter((type) => model.types.includes(type)).map((type) => ` on ${counted(groups(type), levelName(type))}`).join(',')}
            {`.${location.cluster_state === undefined ? '' : ` State: ${location.cluster_state}.`}`}
          </span>
          {domain !== undefined && held.length > 1 && groups('host') === 1 && model.types.includes('host') ? <Status role="attention">{`Every ${erasure ? 'chunk' : 'copy'} is on one host`}</Status> : null}
          <ul className={styles.copyList}>
            {location.acting.map((copy) => (
              <CopyRow key={`${copy.position}-${copy.osd}`} copy={copy} erasure={erasure} model={model} />
            ))}
          </ul>
          {location.acting.length === 0 ? <Status role="error">No OSD holds it</Status> : null}
          {location.assumed.length === 0 ? null : <Status role="info">{`Not certain: it depends on ${location.assumed.map((osd) => `osd.${osd}`).join(', ')}, which the OSD map names but the cluster does not have`}</Status>}
          <span className={styles.muted}>{doubt === undefined ? 'Verified: computed, and equal to what the cluster reports for every placement group.' : `Computed. ${doubt}.`}</span>
        </div>
      </li>
    </ol>
  );
}
