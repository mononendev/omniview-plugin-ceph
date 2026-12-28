# An OSD is down

Its placement groups run with fewer copies. Without `noout`, Ceph marks it out after `mon_osd_down_out_interval` and rebuilds its data on other OSDs. With `noout` (a planned maintenance), the finding waits 30 minutes.

## Look first (read-only)

1. `ceph osd tree down` and `ceph osd find ID` say where it is.
2. On its host: `journalctl -u ceph-osd@ID` (or your orchestrator's logs), and the kernel log for disk errors.
3. In Omniview: the OSD page of the Ceph plugin says why it is down, and the **Shelves** page where its disk is.

## Then

- Start it again: `systemctl start ceph-osd@ID` on its host. With cephadm the unit is `ceph-FSID@osd.ID.service` (`systemctl start ceph-$(ceph fsid)@osd.ID.service`), or run `ceph orch daemon restart osd.ID`; with Rook, the OSD's pod restarts by itself.
- When its disk failed, replace it. `ceph osd safe-to-destroy osd.ID` says whether the data is safe elsewhere.

> **Warning:** `ceph osd destroy` and `ceph osd purge` remove the OSD. Run them only after `safe-to-destroy` says it is safe.
