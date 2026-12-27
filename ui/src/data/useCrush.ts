import { useMemo } from 'react';

import type { BucketBody, OSDBody, RuleBody } from '../ceph';
import { BUCKET_TYPE, OSD_TYPE, RULE_TYPE } from '../ids';
import { crushModel, type CrushModel } from '../model/crush';
import type { CephConnection } from './connection';
import { bodiesOf, useRecords } from './useRecords';

export type CrushRead = {
  /** The hierarchy, once the buckets and the OSDs are read. */
  readonly model: CrushModel | undefined;
  readonly rules: readonly RuleBody[];
  readonly loading: boolean;
  readonly failure: string | undefined;
  readonly retry: () => void;
};

/** The CRUSH hierarchy and the rules of a connection. */
export function useCrush(connection: CephConnection): CrushRead {
  const buckets = useRecords(connection, BUCKET_TYPE);
  const osds = useRecords(connection, OSD_TYPE);
  const rules = useRecords(connection, RULE_TYPE);
  const reads = [buckets, osds, rules];
  const bucketRecords = buckets.records;
  const osdRecords = osds.records;
  const known = buckets.served && osds.served && (buckets.complete || bucketRecords.length > 0) && (osds.complete || osdRecords.length > 0);
  const model = useMemo(() => (known ? crushModel(bodiesOf<BucketBody>(bucketRecords), bodiesOf<OSDBody>(osdRecords)) : undefined), [known, bucketRecords, osdRecords]);
  const ruleRecords = rules.records;
  const ruleBodies = useMemo(() => bodiesOf<RuleBody>(ruleRecords), [ruleRecords]);
  const failed = reads.find((read) => read.state.kind === 'failed')?.state;
  const failure = failed?.kind === 'failed' ? (failed.message ?? 'The CRUSH map could not be read.') : undefined;
  return {
    model,
    rules: ruleBodies,
    loading: model === undefined && failure === undefined,
    failure,
    retry: () => {
      for (const read of reads) if (read.state.kind === 'failed') read.state.retry?.();
    },
  };
}
