# Every OSD of a host is down

The host is off, cut off from the network, or all its OSDs stopped. Its OSDs are listed under this finding. With `noout` set (a planned maintenance), the finding waits 30 minutes.

## Look first (read-only)

1. `ceph osd tree down` lists the down OSDs of the host.
2. Reach the host itself: is it on, and is its network up?
3. In Omniview: the **Failure simulator** of the Ceph plugin shows what the pools need back, and the **Shelves** page which disks are where.

## Then

- Start the host, or its network, or its OSDs: `systemctl start ceph-osd@ID` on the host; with cephadm `systemctl start ceph-FSID@osd.ID.service` or `ceph orch daemon restart osd.ID`, or `systemctl start ceph-FSID.target` for every daemon of the host.
- When the host is gone for good, let Ceph rebuild its data: without `noout`, Ceph marks its OSDs out after `mon_osd_down_out_interval`.
