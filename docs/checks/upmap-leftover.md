# The OSD map has leftover exceptions

The OSD map keeps exceptions (`pg_upmap_items` and others) for OSDs that were removed. Most have no effect now, but one can take effect when an OSD with the same id is made again.

## Look first (read-only)

1. `ceph osd dump | grep upmap` lists the exceptions.
2. On the Overview of the Ceph plugin, the next action says which ones have no effect.

## Then

> **Warning:** An exception that still has an effect (it also maps to OSDs that exist) moves data when it is removed: its placement group goes back to where CRUSH puts it, which is a backfill. Remove those one at a time, when the cluster is clean.

- `ceph osd rm-pg-upmap-items PGID` removes one exception. Remove only those that name an OSD that does not exist.
