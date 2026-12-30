# Data stays with fewer copies

Placement groups have had fewer copies or chunks than their pool wants for an hour, every OSD is up or has been out for an hour, no OSD is too full to take data, and the rule places every copy, but the count of degraded objects has not fallen. Recovery is stuck, waits for something, or is throttled to nothing. Until it ends, one more failure can lose data.

A down OSD that is still in explains degraded data (the check **OSD is down** reports it), and so does one for an hour after Ceph marked it out, while Ceph rebuilds its data. The plugin takes that time as `mon_osd_down_out_interval` after the OSD went down; an OSD that `noout` kept in for longer leaves this check free to fire earlier, and only if the count of degraded objects stops falling. An OSD that waits weeks for a new disk explains nothing: Ceph has rebuilt its data long ago.

Progress is what this connection saw: the count of degraded objects falling. On a busy cluster, new writes to degraded placement groups can hold the count level while recovery works, and the check can then fire although recovery runs; `ceph -s` shows its rate (`recovering, N objects/s`).

## Look first (read-only)

1. `ceph health detail` lists the degraded placement groups; `ceph pg ls degraded` their states.
2. `ceph pg PGID query` of one of them: `recovery_state` says what it waits for (an OSD it probes, a reservation, `blocked_by`).
3. `ceph osd dump | grep flags`: `norecover`, `nobackfill` or `norebalance` stop recovery.
4. `ceph config get osd osd_recovery_max_active` and `osd_max_backfills`, and with mClock `ceph config get osd osd_mclock_profile`: a recovery limited to nothing makes no progress.
5. In Omniview: the **Overview** of the Ceph plugin shows the placement groups by cause.

## Then

> **Warning:** `high_recovery_ops` and higher recovery limits take disk and network time from the clients: their I/O slows while recovery runs. Set them back when it is done.

- Clear a flag that a maintenance left: `ceph osd unset norecover` (or `nobackfill`, `norebalance`).
- Give recovery room: `ceph config set osd osd_mclock_profile high_recovery_ops`, or raise the recovery limits you lowered; set them back when it is done.
- A placement group that waits on peering: restart the primary OSD of it (`ceph pg PGID query` names it) on its host, or `ceph orch daemon restart osd.ID` with cephadm.

> **Warning:** Do not mark objects lost (`ceph pg PGID mark_unfound_lost`) or force a placement group to complete for a recovery that only waits: it gives up data that an OSD still holds.
