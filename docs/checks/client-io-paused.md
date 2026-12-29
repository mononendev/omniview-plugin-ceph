# Client I/O is stopped by a flag

`pauserd` stops every read and `pausewr` every write of every pool, until the flag is cleared.

## Look first (read-only)

1. `ceph osd dump | grep flags` shows the flags that are set.
2. Ask who set it and why. A flag set on purpose for a maintenance should be cleared by the same person.

## Then

- `ceph osd unset pause` clears both flags. Clients go on at once.
