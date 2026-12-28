# Objects have no known copy

No OSD that is up has a current copy of these objects. I/O to them waits.

## Look first (read-only)

1. `ceph health detail` names the placement groups with unfound objects.
2. `ceph pg PGID list_unfound` lists the objects of one of them.
3. `ceph pg PGID query` shows, under `might_have_unfound`, the OSDs that may hold a copy and whether they were asked.

## Then

- Start every OSD that `might_have_unfound` lists as down or not queried. Ceph finds the objects when the OSD comes back.

> **Warning:** `ceph pg PGID mark_unfound_lost revert` or `delete` gives the objects up for good: an older version or nothing remains. Do it only when no OSD can come back. It cannot be undone.
