# Checks

`ceph.yaml` holds the checks of the plugin. `pkg/analysis/problems.go` computes every fact that they read, from the snapshot of the cluster and the analyses of the plugin: a rule is written once, in Go, and a check only compares a state, a time and a param. The steps of each fix are in `docs/checks/`, from read-only commands to what a person does, with a warning before each step that can harm.

## Unknown is never healthy

A fact is absent while the data it needs is not fresh: the connection is not `ok`, or a part that the fact is made of (status, OSD map, usage, placement groups) is not `ok`. A check is then unknown: a finding that it made stays open and is shown as not confirmed. Only a clear resolves it. An SSH connection that ends makes every finding of the cluster old, never resolved.

A health check that somebody muted in Ceph (`ceph health mute`) is no problem for the plugin either: the check that judges it clears.

## From when a check counts

A check that waits counts from when **the fault began**, as the cluster says it:

1. the time the monitors marked an OSD down (`osd_xinfo` `down_stamp` of `ceph osd dump`);
2. the line of the cluster log that raised a health check, or that first listed a flag (`ceph log last 500 info cluster`, and `10000` lines when 500 do not date everything that is raised and set). The log is read at the start and when the raised checks or the flags change.

Where neither says it, the check counts from when the connection first saw the fault, and its message says "first seen by this connection at". It is never unknown for that alone: a real failure must not be silent because the log cannot be read. That time starts again with the connection.

| Check | Severity | Counts from | Waits |
|---|---|---|---|
| `cluster.data-unavailable` | error | `PG_AVAILABILITY` raised | 2 min (peering is normal) |
| `cluster.objects-unfound` | error | no wait: a state | – |
| `cluster.data-damaged` | error | no wait: a state | – |
| `cluster.client-io-paused` | error | the later of `pauserd` and `pausewr` set | 1 min |
| `cluster.flag-left-set` (each flag) | warning | the flag set | 2 h |
| `cluster.recovery-blocked` | warning | `PG_BACKFILL_FULL` or `PG_RECOVERY_FULL` raised | 10 min |
| `cluster.cannot-place` | warning | `PG_DEGRADED` raised | 10 min |
| `cluster.health-error` (each code) | error | the code raised | 1 min |
| `cluster.health-warning` (each code) | warning | the code raised | 5 min |
| `cluster.one-host` | info | no time: the design | – |
| `cluster.upmap-leftover` | info | no time: a state | – |
| `host.down` | warning | the newest down time of its OSDs | 5 min, 30 min under `noout` |
| `host.single-point` | warning | no time: the design | – |
| `osd.down` | warning | its down time | 5 min, 30 min under `noout` |
| `osd.full` | error | no wait: a state | – |
| `osd.nearfull` | warning | no wait: a state | – |
| `pool.one-copy`, `pool.min-size-one` | warning | no time: a setting | – |
| `pool.full` | error | no wait: a state | – |
| `pool.nearfull` | warning | no wait: a state | – |

Every wait is a param of the check that a person can change for a connection.

## What causes what

- `host.down` explains the `osd.down` of its OSDs: those name the host as their owner (`ownerKind: Host`) while the whole host is down, so the list shows one problem with its OSDs under it, and both wait the same time.
- An OSD that is down explains the placement groups that are degraded because of it: no finding is made for them. `cluster.cannot-place` tells only those that are short of copies with every OSD up. A rebalance or a recovery that goes on (`OBJECT_MISPLACED`, backfilling) is no problem.
- `cluster.data-unavailable` stays a problem of its own, because clients wait now: its message names the cause that the plugin found, such as "host host00 is down".
- `cluster.one-host` and `host.single-point` are never both judged: a cluster of one host is a limit of the design, a note; a pool that depends on one host of many is a warning. `host.single-point` is judged only while nothing is down or moving, so that a failure does not show as a design fault.

## Which health check goes where

`analysis.Covered` lists the health checks of Ceph that a check of its own judges; `analysis.ActionChecks` maps each next action of the Overview to its check, or says why none judges it. Every other code that Ceph raises, a code of a later release among them, is judged by `cluster.health-error` or `cluster.health-warning` by its severity. `TestEveryActionIsACheckOrLeftOut` holds every id of `pkg/analysis/actions.go` to this.

Left out, with why:

- `OBJECT_MISPLACED`: data that moves to where CRUSH wants it is a normal rebalance.
- `PLACEMENT_MISMATCH`: it says that the plugin's predictions are not reliable, not that the cluster has a problem.
- `HOST_LOSS_RECOVERY`: a note on a loss that has not happened.
- The balancer or the autoscaler off: a setting; what it leads to is `osd.nearfull` and Ceph's own warnings of PG counts.
- An OSD that flaps: Ceph has no signal of it that the plugin reads, and the plugin keeps no history.
- Placement groups one by one: up to 10,000 rows for one failure; their causes are told on the host and the OSD.
- The "Disks to look at" of the Shelves page: it needs the broker on the hosts, which runs only while the page is open.

## Fixtures

`fixtures/` is made by `TestChecks` of `pkg/plugin` from the plugin's own records: the clusters of `pkg/cephcmd/testdata` and the generator of 1,000 OSDs, read by the cluster package, with edits of what Ceph answers (never of a fact). Run `go test ./pkg/plugin -run TestChecks -update` after a change of a check or of the facts. The clock of a test is not the fixture's: a time that the connection first saw is set to a fixed time of the scenario.

## Known limits

- A monitor that restarts can log a raised check again: the check then counts from the restart, later than the fault began.
- A flag that was set before the oldest line of the log, and was changed only by update lines since, counts from when the connection first saw it.
- `osd.nearfull` does not say when the OSD will be full: the plugin keeps no history of its use.
