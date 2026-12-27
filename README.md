# Ceph plugin

Read-only Omniview plugin for any Ceph cluster: Proxmox VE managed, cephadm, Rook or manual. It shows an overview with the next actions to take, the CRUSH hierarchy, pools with what survives a failure, OSDs, capacity and balance, recovery progress and the stored configuration. It never changes a cluster.

## Pages

- **Overview**: the health, the next actions with their evidence and commands to copy, capacity, recovery, client I/O and what could not be read.
- **CRUSH map**: the hierarchy as a tree or as a map of areas. Choose a pool or a rule to see which OSDs it can use and where its copies are; look up a placement group or an object to see each step to its OSDs.
- **Failure simulator**: what a short outage or the loss of the disks of any hosts, buckets or OSDs does to each pool, and what recovery then moves and fills. It is a calculation on what was read.
- **Lists with a page for each object**: pools, OSDs, placement groups with problems, monitors, managers, metadata servers and file systems.

A server that fails is not the same as lost disks: its disks can be in a shelf that another host reaches. The pages say "if the disks of this host are lost" for the second. A prediction says whether the cluster confirms it; one that is unconfirmed, uncertain or approximate is never shown as safe.

Releases 18 (Reef), 19 (Squid) and 20 (Tentacle) are supported.

## How it reads a cluster

The plugin runs a fixed table of typed `ceph ... --format json` commands. The table holds no command that can change state; `balancer execute`, `balancer optimize`, `config-key`, `auth`, `tell` and `daemon` are left out although Ceph marks some of them as reads. A test compares the table with an explicit allowlist.

Create a cephx user for it from that table instead of `allow r`, which would also permit `config-key get` and `balancer execute`. cephx matches the command prefix, so `health detail` needs `health`, `osd df tree` needs `osd df`, `pg dump pgs_brief` needs `pg dump`, `osd pool ls detail` needs `osd pool ls` and `df detail` needs `df`. Monitor and manager commands are allowed separately:

```sh
ceph auth get-or-create client.omniview-ro \
  mon 'allow command "status", allow command "health", allow command "osd dump", allow command "osd crush dump", allow command "osd tree", allow command "osd pool ls", allow command "osd erasure-code-profile ls", allow command "osd erasure-code-profile get", allow command "config dump", allow command "osd metadata", allow command "mon dump", allow command "mgr dump", allow command "fs dump", allow command "versions"' \
  mgr 'allow command "osd df", allow command "pg dump", allow command "pg ls", allow command "df", allow command "osd pool stats", allow command "osd pool autoscale-status", allow command "balancer status", allow command "progress json", allow command "osd ok-to-stop", allow command "osd safe-to-destroy", allow command "device ls", allow command "crash ls"'
```

`cephcmd.Capabilities()` produces these two lists from the table, and a refused read names the capability it needs. These capabilities are derived from the table and the cephx prefix rule; they have not yet been tried on a running cluster.

A cluster is identified by its `fsid`. The plugin states it as the link key `ceph.fsid`; hosts, pools and images state `ceph.host`, `ceph.pool` and `ceph.rbd.image`, so Omniview joins them to the records of the Proxmox VE plugin that name the same things.

Absent, denied, stale and zero are different things everywhere: a part that the cluster refused is `denied`, one that the release does not have is `unsupported`, one not read yet is `pending`, one whose last read failed is `stale` (it keeps older data, with its time) or `failed` (no data), and a zero is a measured zero.

**How it refreshes.** `ceph status` has its own lane and runs every 10 seconds; the first snapshot is published right after it, so a connection starts in seconds and the other parts follow one at a time. A cluster without an active manager (`mgrmap.available` false) does not get the manager commands; their parts say `no_active_manager`. When `status` fails, the connection is `lost` (the hosts do not answer) or `no_quorum` (the monitors do not answer), and every part becomes `stale` with the time of its data and that cause; no prediction is then `verified`. A cluster that answers with another fsid ends the session: reads fail with `CONFLICT` and no data of either cluster is shown.

## Load on the cluster

Besides `status`, a part is read at most once every 30 seconds, longer after a slow or large read (up to 10 minutes). When `status` reports a change of the OSD map, the PG states or the health, those parts are read again after 10 seconds instead, longer after a slow or large read, so that an OSD that just failed shows within seconds. A failed read waits 30 seconds, then twice as long each time, up to 5 minutes; a denied or unsupported one waits 5 minutes. The reads are spread by up to 20 % so that connections do not read in step. The monitor parts are read before the manager parts; after a manager command times out, the other manager parts wait for the next pass, which starts with the ones tried longest ago. Answers that carry no fsid are kept only after `status`, read after them, still reports the cluster's fsid. In the worst case, a cluster whose maps change every few seconds:

| Reads | Commands per minute |
| --- | --- |
| `status` | 6 |
| `status` after a pass, to confirm the fsid (at most 2 per pass) | 12 |
| OSD map on change: `osd dump`, `osd crush dump`, `osd dump`, `osd tree` every 10 s | 24 |
| PGs and health on change, every 10 s | 12 |
| 14 other parts, at most 2 reads each | 28 |
| **Worst case** (`cluster.WorstCaseCommandsPerMinute`) | **82** |

`osd ok-to-stop`, `osd safe-to-destroy` and `pg ls` run only when a page or an action asks for them. At most one large read runs at a time for each connection. Object names and configuration values are off until a connection opts in.

## Connections

| Setting | Default | Holds |
| --- | --- | --- |
| Ceph cluster files | `~/.config/omniview-ceph/clusters.yaml` | Direct clusters, strict schema below |
| Proxmox VE cluster files | `~/.config/omniview-proxmox/clusters.yaml` | The file of the Proxmox VE plugin |

A change of a setting loads the connections again; a listed file that does not exist is skipped.

**Proxmox VE file.** Only `id`, `name`, the host of `url` and an optional `ssh` section are read. A cluster gets the connection id the Proxmox VE plugin gives it, so Omniview shows one cluster. The API token of that file is never read into a value of this plugin and never used. The host of the url is the host to reach, and `ceph` runs there as it is. When both files list the same cluster, the connection that starts second finds the fsid already connected and does not start (`CONFLICT`, naming the other connection): one cluster is not read twice.

**Own file.** Every field that is not listed is an error.

```yaml
clusters:
  - id: lab                       # required: lower case letters, digits, '-', '.', '_'
    name: Lab                     # optional
    fsid: 6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11   # optional: refuse a cluster that answers with another one
    sensitive: false              # optional: show the values of the stored configuration (secret options stay hidden)
    hosts: [ceph1.lan, ceph2.lan] # required unless run.mode is rook
    ssh:                          # optional; the SSH configuration of the person decides what is missing
      user: root
      port: 22
      identity_file: ~/.ssh/id_ed25519
    run:
      mode: plain                 # plain (default), cephadm or rook
      user: omniview-ro           # cephx user; client.admin when absent
      cluster: ceph               # plain only
      rook:                       # rook only
        context: prod
        namespace: rook-ceph
        deployment: rook-ceph-tools
```

Object names and configuration values are sensitive: they stay off until `sensitive: true`, which only this file can give. A connection without a pinned `fsid` learns it on its first start and refuses a different cluster afterwards. A connection carries no secret and no path of a key. `identity_file` is read from the file when a connection starts. `mode: rook` is described by the schema and refused when the connection starts: this release does not run `ceph` in a Rook toolbox.

## What this release does not include yet

The SSH transport that runs `ceph` on a host comes from the shared Systems Broker packages and is not merged. Until then a connection reports that it cannot reach its hosts. The plugin is written against `cephcmd.Runner`, so the transport needs no change in the plugin.

## Resource types

Every type states the fsid as its environment (`ceph.fsid.v1`, strong and exclusive), so history follows a cluster across connections. The lists come from the newest snapshot of the cluster, which is read at an interval; a watch sends the records that changed and the ones that appeared or went, and nothing for a snapshot in which a kind did not change.

| Type | Id | Link keys |
| --- | --- | --- |
| `ceph::v1::Cluster` | fsid | holds `ceph.fsid` |
| `ceph::v1::Host` | host name | holds `ceph.host` |
| `ceph::v1::OSD` | `osd.<n>` | |
| `ceph::v1::Pool` | pool id | holds `ceph.pool` |
| `ceph::v1::CrushBucket` | CRUSH bucket id | |
| `ceph::v1::CrushRule` | rule id | |
| `ceph::v1::PlacementGroup` | pg id; the list holds the problem PGs only, a get finds any PG | |
| `ceph::v1::Monitor`, `Manager`, `MetadataServer` | name | |
| `ceph::v1::Filesystem` | name | |

A key is written only when the SDK's kind accepts the value: a host bucket named by a fully qualified name has no `ceph.host`. Relationships: OSD is a member of its host, a pool uses its CRUSH rule, a bucket is a member of its parent, a PG is a member of its pool, a metadata server is a member of its file system, a file system uses its pools.

**Absent, denied, stale and zero.** A member that the cluster did not report is absent, never zero. A kind whose part has no data has no list: the read says `FORBIDDEN` with the command that was refused, `UNSUPPORTED` for a command the release or an unloaded module lacks, or `UNAVAILABLE` for a part that was not read yet. A part that failed after it had data keeps that data, and the `unread` member of each record names the parts that are not fresh, with the time of their data. A part is `ok` only when it was read after the last interruption of the connection or the manager and at the version that the newest `status` reports; otherwise it is `stale` with the cause `interrupted` or `changed`. The cluster record also holds `data_as_of` (the snapshot time to the minute, so that the record of a quiet cluster does not change with every read), the state of every part with its cause (`connection_lost`, `no_quorum`, `wrong_cluster`, `no_active_manager`, `changed`, `interrupted`, `denied`, `unsupported`, `not_found`, `timeout`, `too_large`, `malformed`, `inconsistent`, `failed`) and, for a part that is not ok, the time of its data, the connection (`ok`, `lost`, `no_quorum` or `mismatch`, since when) and the manager (`ok`, `none` or `unknown`). The placement group list holds at most the first problem PGs; when it is cut, its count is the real total and its coverage is partial.

## Metrics

Finite metrics of the newest snapshot, with the time the cluster was read, in the `current` shape only: the plugin keeps no history. Cluster: raw capacity, used and available, stored by clients, client read and write throughput and IOPS, recovery throughput and objects, the degraded and misplaced fractions. Pool: stored, used, available, objects, used fraction, read and write throughput and IOPS. OSD: size, used, available, utilization, placement groups. A value that Ceph did not report is `missing`; a refused part is `denied`. OSD latency is not offered: no command of the table reads it.

## Read actions

Connection actions that a window and an agent both run. They change nothing, and the commands they suggest are text. Every answer holds `data`: the snapshot time, the oldest read time of the parts it used, the connection state and whether any of them is stale. An answer larger than 512 KiB is refused.

| Agent tool | Action | Parameters |
| --- | --- | --- |
| `ceph_survival` | `survival` | `pool` (optional): what survives the loss of a failure domain, for each pool, and how far to trust it |
| `ceph_next_actions` | `next-actions` | none: what to do next, most urgent first |
| `ceph_explain_osd` | `explain-osd` | `osd` (required): why it is down, out, slow or full, CRUSH path, devices, pools, problem PGs, and its stored configuration (values only with `sensitive: true`) |
| `ceph_simulate_loss` | `simulate-loss` | `mode` (required): `outage` or `permanent`; `osds`, `buckets` or `groups` (sets of OSDs that fail together, such as a shelf): the effect on each pool, and for `permanent` what recovery moves and fills, and whether Ceph marks the lost OSDs out by itself (not with `noout`, when a whole subtree of `mon_osd_down_out_subtree_limit` or larger is down, or below `mon_osd_min_in_ratio`). A pool the engine cannot compute is `uncertain`, never safe. One simulation runs at a time for each connection |
| `ceph_locate_pg` | `locate-pg` | `pg` (required): the OSDs of a placement group and how CRUSH chose them |
| `ceph_pool_placement` | `pool-placement` | `pool` (required), `after`, `epoch`: how many placement groups of the pool each OSD holds, 2,000 OSDs per answer; `next_after` starts the next page, and `epoch` of the previous page makes the answer say `epoch_changed` when the pages do not fit together |
| `ceph_locate_object` | `locate-object` | `pool`, `name` (required), `namespace`: the PG and the OSDs of an object. The name is used for the hash and is not returned or logged. A pool that the placement engine cannot compute is `UNSUPPORTED` with the reason |

## Development

```sh
GOWORK=off go build ./... && GOWORK=off go vet ./... && GOWORK=off go test ./...
cd ui && pnpm install && pnpm typecheck && pnpm lint && pnpm test && pnpm build
hack/package.sh 0.0.0 linux_amd64        # builds, packs and verifies dist/ceph-linux_amd64.tar.gz
```

`pkg/placement` computes CRUSH placement offline; `pkg/cephcmd`, `pkg/cluster` and `pkg/analysis` read and analyse a cluster; `pkg/connections` and `pkg/plugin` are the plugin.

## Releases

Every release needs release notes in `docs/releases/<version>.md`, committed before tagging. The publish workflow fails before the build if the file is missing or has only headings. The plugin is built on a plugin-sdk revision that holds the `ceph.*` link kinds; an older host is not sent them.
