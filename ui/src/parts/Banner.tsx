import { Notice, Status } from '@omniviewdev/kit';

import type { AnswerData, ClusterBody } from '../ceph';
import { ageOf, type Trouble } from '../model/freshness';
import { stoppedOf, stoppedText, UNPAUSE } from '../model/stopped';
import { CommandList } from './CommandList';
import styles from './parts.module.css';

/** Over everything on a page: what is old, since when and why. */
export function Banner({ trouble }: { readonly trouble: Trouble | undefined }) {
  return trouble === undefined ? null : <Notice tone={trouble.tone} title={trouble.title} live="status">{trouble.text}</Notice>;
}

/** Over everything on a page: that a flag stops all client I/O, which one, and the command that ends it, as text. `said` is what an answer on the page says of it. */
export function Paused({ cluster, said }: { readonly cluster: ClusterBody | undefined; readonly said?: string | undefined }) {
  const stopped = stoppedOf(cluster?.flags, said);
  return stopped === undefined ? null : (
    <div className={styles.paused}>
      <Notice tone="error" title={stopped.title} live="status">{stoppedText(stopped, cluster)}</Notice>
      <CommandList commands={[UNPAUSE]} />
    </div>
  );
}

/** Beside an answer that was computed from data that is old or not complete. */
export function Aged({ data, cluster }: { readonly data: AnswerData | undefined; readonly cluster: ClusterBody | undefined }) {
  const age = ageOf(data, cluster);
  return age === undefined ? null : (
    <p className={styles.prose}>
      <Status role={age.kind === 'old' ? 'attention' : 'info'}>{`${age.label}:`}</Status> {age.text}
    </p>
  );
}
