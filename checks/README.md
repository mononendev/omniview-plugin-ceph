# Checks

`ceph.yaml` holds the checks of the plugin. `pkg/analysis/problems.go` computes every fact that they read, from the snapshot of the cluster and the analyses of the plugin: a rule is written once, in Go, and a check only compares a state, a time and a param. The steps of each fix are in `docs/checks/`, from read-only commands to what a person does, with a warning before each step that can harm.

## Unknown is never healthy

A fact is absent while the data it needs is not fresh: the connection is not `ok`, or a part that the fact is made of (status, OSD map, usage, placement groups) is not `ok`. A check is then unknown: a finding that it made stays open, and Omniview moves it out of the problems into "Couldn't evaluate" (see [Data that is not current](#data-that-is-not-current)). Only a clear resolves it. An SSH connection that ends never resolves a finding.

A health check that somebody muted in Ceph (`ceph health mute`) is no problem for the plugin either: the check that judges it clears.

## From when a check counts

A check that waits counts from when **the fault began**, as the cluster says it:

1. the time the monitors marked an OSD down, never earlier than this connection can prove: the time of the OSD map of the epoch it went down in (`down_at`), when the connection read that map; else the log line that marked it down after its last boot (`osd.N marked itself down`, `osd.N failed (…)`, `osd.N marked down after no beacon`); else `down_stamp` of `osd_xinfo`, only when it is later than a map in which the connection saw the OSD up or its last boot line. `down_stamp` alone proves nothing: when an OSD stops cleanly, fails with a refused connection or is marked down with `--definitely-dead`, the monitors copy the old `osd_xinfo` over the new stamp, and it keeps the time of an older down (Reef, Squid and Tentacle);
2. the line of the cluster log that raised a health check, or that first listed a flag (`ceph log last 500 info cluster`, and `10000` lines when 500 do not date everything that is raised, set and down). The log is read at the start and when the raised checks, the flags or the down OSDs change.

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
| `cluster.redundancy-reduced` | warning | the latest of `PG_DEGRADED` raised, the last fall of the degraded objects and the out of the last down OSD | 60 min |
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
- An OSD that is down and still in explains the placement groups that are degraded because of it: no finding is made for them. Once Ceph marks it out (taken as `mon_osd_down_out_interval` after it went down), it explains them for an hour more, while Ceph rebuilds its data; an OSD that waits weeks for a disk hides nothing. `cluster.cannot-place` tells those that the rule cannot place, `cluster.recovery-blocked` those that wait for room. `cluster.redundancy-reduced` tells the rest: `PG_DEGRADED` with every OSD up or out and nothing of those in the way, when the count of degraded objects has not fallen for an hour (a recovery stuck, a peering that hangs, recovery throttled to nothing). A rebalance (`OBJECT_MISPLACED`) or a recovery that makes progress is no problem. Progress is what this connection saw: after it starts, a stuck recovery counts from when `PG_DEGRADED` was raised. On a busy cluster, new writes can hold the count level while recovery works, and the check can fire although recovery runs.
- `cluster.data-unavailable` stays a problem of its own, because clients wait now: its message names the cause that the plugin found, such as "host host00 is down".
- `cluster.one-host` and `host.single-point` are never both judged: a cluster of one host is a limit of the design, a note; a pool that depends on one host of many is a warning. `host.single-point` is judged only while nothing is down or moving, so that a failure does not show as a design fault.

## Which health check goes where

`analysis.Covered` lists the health checks of Ceph that a check of its own judges. A covered code whose check finds nothing that explains it, such as `OSD_NEARFULL` while no OSD is above the ratio by the plugin's count, or `OSDMAP_FLAGS` for a flag that no check judges (`full`, `notieragent`), is judged by `cluster.health-error` or `cluster.health-warning` instead, so that no raised code is silent (`TestNoRaisedCodeIsSilent`). Past 64 codes, the last entry `MORE` says how many more are raised. `analysis.ActionChecks` maps each next action of the Overview to its check, or says why none judges it. Every other code that Ceph raises, a code of a later release among them, is judged by `cluster.health-error` or `cluster.health-warning` by its severity. `TestEveryActionIsACheckOrLeftOut` holds every id of `pkg/analysis/actions.go` to this.

Left out, with why:

- `OBJECT_MISPLACED`: data that moves to where CRUSH wants it is a normal rebalance.
- `PLACEMENT_MISMATCH`: it says that the plugin's predictions are not reliable, not that the cluster has a problem.
- `HOST_LOSS_RECOVERY`: a note on a loss that has not happened.
- The balancer or the autoscaler off: a setting; what it leads to is `osd.nearfull` and Ceph's own warnings of PG counts.
- An OSD that flaps: Ceph has no signal of it that the plugin reads, and the plugin keeps no history.
- Placement groups one by one: up to 10,000 rows for one failure; their causes are told on the host and the OSD.
- The "Disks to look at" of the Shelves page: it needs the broker on the hosts, which runs only while the page is open.

## Data that is not current

During a rebalance every finished backfill makes a new OSD map epoch, so the OSD map is behind most of the time. The facts of OSDs, hosts and pools still come from it when it is behind only because Ceph reports a newer version, and nothing changed since that matters: the rule of a pull (the same OSDs, up and in, with the same last change times, no new failure check, no more placement groups in a bad state, at most a minute old). An OSD that goes down makes the map unsettled until it is read again, which happens at once on such a change.

`since` is never later than when this connection first saw a fault, nor later than now: the monitors' clock can differ from the host's. A code that the long read of the log did not date is not looked up again until it clears.

When the connection is lost, or a part has no fresh data, its facts are absent: a check cannot tell, and an open finding stays open. What a person sees in Omniview 0.37.0 (seen with the SSH connection cut for 80 seconds, `osd.down` open):

- Within seconds the finding leaves the problems: the row, the count and the badge go down by one, and it is not in the Resolved list. At the foot of the list, "Couldn't evaluate (N)" appears, closed: opened, it lists the finding with its sentence first, then one row "A check could not decide for some objects." for each check that could not tell.
- About 30 seconds later, the connection's own row "Not responding – <cluster>: The source is unavailable." is a problem of its own.
- When SSH answers again, the finding comes back among the problems as it was, with its first time, and "Not responding" resolves.

The plugin does not keep old facts to hold it among the problems: a check whose wait ends during the outage would then report what nobody saw.

`OSDMAP_FLAGS` is judged by the flags that its message names, not by the OSD map that the connection read: the health check follows the map, and is behind or ahead of the read for a while.

## How Omniview shows the findings

- A pool and the cluster carry a name for a person (the pool's name, the connection's name); Omniview 0.37.0 shows it where it may.
- `osd.down` names the host as the owner of the OSD (`ownerKind`, `ownerName`) while every OSD of the host is down, and its message says so then: Omniview takes the owner when the sentence changes, and lists the OSD under the host's finding. While the host is up the two values are empty, and Omniview shows them as they are: an evidence value is always there.
- An OSD whose row was on screen before its host's finding came stays a row of its own while the list stays open, with "↳ <host>" beside it: Omniview 0.37.0 moves no row that a person already sees (`ui-next/plugins/host/problems/list.ts`, `asOf`; `backend/pkg/problems/arrange.go`, `pinned`). The badge counts it under the host already. When the person opens the list again or searches, it is under the host. Seen with osd.2 down six minutes before osd.0 and osd.1: "Every OSD of a host is down · 2 under it" and "An OSD is down ↳ pve-sandbox" in the open list, "3 under it" after the list was opened again. When the host comes back and one OSD stays down, that OSD is a row of its own again, with no owner, also in a list that stays open. The owner is no cause: the rule that a fault that began more than a minute before its cause's is not put under it (`explains`, `since`) does not apply to it.
- The fix pages name the plugin's pages (Failure simulator, Shelves, the OSD page) in bold: Omniview 0.37.0 has no link into a plugin's page from a fix page.

## Fixtures

`fixtures/` is made by `TestChecks` of `pkg/plugin` from the plugin's own records: the clusters of `pkg/cephcmd/testdata` and the generator of 1,000 OSDs, read by the cluster package, with edits of what Ceph answers (never of a fact). Run `go test ./pkg/plugin -run TestChecks -update` after a change of a check or of the facts. The clock of a test is not the fixture's: a time that the connection first saw is set to a fixed time of the scenario.

## Known limits

- A monitor that restarts can log a raised check again: the check then counts from the restart, later than the fault began.
- A flag that was set before the oldest line of the log, and was changed only by update lines since, counts from when the connection first saw it.
- `osd.nearfull` does not say when the OSD will be full: the plugin keeps no history of its use.
- "First seen by this connection", and the progress of a recovery, start again with the plugin: it keeps no state across a restart. Keeping it would need a file of the plugin's own per cluster, read and written as the checks run; the cluster log dates most faults anyway.
