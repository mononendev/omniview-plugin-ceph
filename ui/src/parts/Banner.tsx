import { Notice, Status } from '@omniviewdev/kit';

import type { AnswerData, ClusterBody } from '../ceph';
import { ageOf, PLACEMENT_PARTS, type Trouble } from '../model/freshness';
import styles from './parts.module.css';

/** Over everything on a page: what is old, since when and why. */
export function Banner({ trouble }: { readonly trouble: Trouble | undefined }) {
  return trouble === undefined ? null : <Notice tone={trouble.tone} title={trouble.title} live="status">{trouble.text}</Notice>;
}

/** Beside an answer that was computed from data that is old or not complete. */
export function Aged({ data, cluster, parts = PLACEMENT_PARTS }: { readonly data: AnswerData | undefined; readonly cluster: ClusterBody | undefined; readonly parts?: readonly string[] }) {
  const age = ageOf(data, cluster, parts);
  return age === undefined ? null : (
    <p className={styles.prose}>
      <Status role={age.kind === 'old' ? 'attention' : 'info'}>{`${age.label}:`}</Status> {age.text}
    </p>
  );
}
