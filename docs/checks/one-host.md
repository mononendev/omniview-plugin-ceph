# Every OSD is on one host

This is a limit of the design, not a fault. When the host is off, every pool stops. When its disks are lost, every pool is lost.

## Look first (read-only)

1. `ceph osd tree` shows the hosts.
2. In Omniview: the **Failure simulator** of the Ceph plugin shows what a loss does.

## Then

- Add hosts with OSDs and use rules that spread copies over hosts, or accept the limit for a test or a lab.
