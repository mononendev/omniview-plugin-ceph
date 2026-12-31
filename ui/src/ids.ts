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

/** The part of the cluster that gives each type its records: why there is no list while it is not read. */
export const PART_OF_TYPE: Readonly<Record<string, string>> = {
  [HOST_TYPE]: 'osdmap', [OSD_TYPE]: 'osdmap', [POOL_TYPE]: 'osdmap', [BUCKET_TYPE]: 'osdmap', [RULE_TYPE]: 'osdmap', [PG_TYPE]: 'pgs', [MONITOR_TYPE]: 'mons', [MANAGER_TYPE]: 'mgrs', [MDS_TYPE]: 'fs', [FILESYSTEM_TYPE]: 'fs',
};

/** The start page of the plugin: its clusters, and why one did not start. */
export const CLUSTERS_PAGE = 'clusters';
export const OVERVIEW_PAGE = 'overview';
export const CRUSH_PAGE = 'crush';
export const SIMULATE_PAGE = 'simulate';
export const SSH_PAGE = 'ssh';
export const SHELVES_PAGE = 'shelves';
export const POOL_PAGE = 'detail-pool';
export const OSD_PAGE = 'detail-osd';
export const PG_PAGE = 'detail-pg';

/** The broker section of the Shelves page, on the record of the cluster (`pkg/plugin/brokerkept.go`): what a host keeps of the broker, its removal, and the stop of an upload. For people only. */
export const BROKER_ACTIONS = { kept: 'broker-kept', remove: 'broker-remove', stop: 'broker-stop' } as const;

/** The actions of the accepted risks, on the record of the cluster (`pkg/plugin/accepted.go`). They write the plugin's own file and nothing in the cluster. */
export const ACCEPT_ACTIONS = { accept: 'accept-risk', stop: 'stop-accepting', confirm: 'confirm-accepted' } as const;

/** The read actions of the backend (`pkg/plugin/actions.go`). */
export const ACTIONS = {
  survival: 'survival',
  nextActions: 'next_actions',
  explainOSD: 'explain_osd',
  locateObject: 'locate_object',
  locatePG: 'locate_pg',
  poolPlacement: 'pool_placement',
  simulateLoss: 'simulate_loss',
  shelves: 'shelves',
  shelvesRetry: 'shelves-retry',
  readFailure: 'read-failure',
} as const;
