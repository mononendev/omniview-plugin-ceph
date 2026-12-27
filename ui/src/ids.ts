/** The resource provider the plugin's backend serves its types under. */
export const PROVIDER = 'ceph';

/** The type of the one record that describes the cluster: its id is the cluster's fsid. */
export const CLUSTER_TYPE = 'ceph::v1::Cluster';
export const HOST_TYPE = 'ceph::v1::Host';
export const OSD_TYPE = 'ceph::v1::OSD';
export const POOL_TYPE = 'ceph::v1::Pool';
export const BUCKET_TYPE = 'ceph::v1::CrushBucket';
export const RULE_TYPE = 'ceph::v1::CrushRule';
export const PG_TYPE = 'ceph::v1::PlacementGroup';
export const MONITOR_TYPE = 'ceph::v1::Monitor';
export const MANAGER_TYPE = 'ceph::v1::Manager';
export const MDS_TYPE = 'ceph::v1::MetadataServer';
export const FILESYSTEM_TYPE = 'ceph::v1::Filesystem';

export const OVERVIEW_PAGE = 'overview';
export const CRUSH_PAGE = 'crush';
export const SIMULATE_PAGE = 'simulate';
export const POOL_PAGE = 'detail-pool';
export const OSD_PAGE = 'detail-osd';
export const PG_PAGE = 'detail-pg';

/** The read actions of the backend (`pkg/plugin/actions.go`). */
export const ACTIONS = {
  survival: 'survival',
  nextActions: 'next-actions',
  explainOSD: 'explain-osd',
  locateObject: 'locate-object',
  locatePG: 'locate-pg',
  poolPlacement: 'pool-placement',
  simulateLoss: 'simulate-loss',
} as const;
