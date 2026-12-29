# Recovery stops at a full OSD

Ceph does not move data to an OSD above the `backfillfull` ratio. Copies that are missing stay missing.

## Look first (read-only)

1. `ceph osd df tree` shows how full each OSD is.
2. `ceph pg ls backfill_toofull` lists the waiting placement groups.
3. In Omniview: the **Overview** of the Ceph plugin shows the capacity, and the OSD page why an OSD is full.

## Then

- Add OSDs, or delete data you do not need.
- `ceph balancer status`: a balancer that is on moves data away from the fullest OSDs.

> **Warning:** Raising `backfillfull_ratio` (`ceph osd set-backfillfull-ratio`) lets recovery go on, but the OSD can then fill up and stop writes. Raise it a little and only for a short time.
