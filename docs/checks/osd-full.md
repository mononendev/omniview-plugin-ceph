# An OSD is full or nearly full

At the full ratio, Ceph stops writes to every placement group that has a copy on the OSD. The fullest OSD, not the total, decides.

## Look first (read-only)

1. `ceph osd df tree` shows how full each OSD is, and its weight.
2. `ceph balancer status` and `ceph osd pool autoscale-status`.
3. In Omniview: the OSD page of the Ceph plugin says why it is fuller than others.

## Then

- Add OSDs, delete data you do not need, or turn the balancer on (`ceph balancer on`).

> **Warning:** Raising `full_ratio` lets writes go on but leaves no room for recovery. Raise it a little and only until there is room.
