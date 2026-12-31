# Ceph plugin

Omniview plugin for any Ceph cluster: Proxmox VE managed, cephadm, Rook or manual. It shows an overview with the next actions to take, the CRUSH hierarchy, pools with what survives a failure, OSDs, capacity and balance, recovery progress and the stored configuration. It changes a cluster only where its entry in the plugin's own cluster file says `changes: true`, and then only in three guarded ways (see [Changes](#changes)); every other connection is read-only.

It needs Omniview 0.37.0 or later. It is built on plugin-sdk v0.86.0 and the UI packages (`@omniviewdev/kit`, `@omniviewdev/runtime`, `@omniviewdev/vite-plugin`) 0.37.0.

## Pages

- **Clusters**: the start page of the plugin, where it opens. Every cluster of the plugin's files as a card with Open, Connect and **Check host key**, and for each cluster that did not start, why, in the plugin's own words with the advice (an unknown host key, an unsafe key file and the command that fixes it, a refused login), and the time of the failure. The window says a failed start in one line of its own ("Access denied"), so this page is where the reason is read. An approved key connects the cluster at once. A page of a cluster opened with no cluster chosen says so and leads here.
- **Overview**: the health, the next actions with their evidence and commands to copy, capacity, recovery, client I/O and what could not be read.
- **Checks**: what is wrong is a finding in Omniview's Problems, on Home and on the pages of the cluster, its hosts, OSDs and pools (see [Checks](#checks)).
- **CRUSH map**: the hierarchy as a tree or as a map of areas. Choose a pool or a rule to see which OSDs it can use and where its copies are; look up a placement group or an object to see each step to its OSDs.
- **Failure simulator**: what a short outage or the loss of the disks of any hosts, buckets or OSDs does to each pool, and what recovery then moves and fills. It is a calculation on what was read.
- **Shelves**: the disk shelves and slots of the OSDs, with `ssh.broker.enabled` (see [Shelves and slots](#shelves-and-slots)). Each slot shows its OSDs with their state, use and class, or that it is empty or not known and why. The page of an OSD shows the slot of its data, DB and WAL devices, and the failure simulator offers the loss of a shelf and the loss of the disks behind a host.
- **Lists with a page for each object**: pools, OSDs, placement groups with problems, monitors, managers, metadata servers and file systems.
- **Storage → Block images, S3 buckets, S3 users** (0.3.0): which RBD images and S3 buckets exist, read-only, with their own cephx users (see [Storage explorer](#storage-explorer-block-images-and-s3-030)). Nothing is read before one of these pages opens.

A server that fails is not the same as lost disks: its disks can be in a shelf that another host reaches. The pages say "if the disks of this host are lost" for the second. A prediction says whether the cluster confirms it; one that is unconfirmed, uncertain or approximate is never shown as safe.

Releases 18 (Reef), 19 (Squid) and 20 (Tentacle) are supported.

## How it reads a cluster

The plugin runs a fixed table of typed `ceph ... --format json` commands. The table holds no command that can change state; `balancer execute`, `balancer optimize`, `config-key`, `auth`, `tell` and `daemon` are left out although Ceph marks some of them as reads. A test compares the table with an explicit allowlist.

Create a cephx user for it from that table instead of `allow r`, which would also permit `config-key get` and `balancer execute`. cephx matches the command prefix, so `health detail` needs `health`, `osd df tree` needs `osd df`, `pg dump pgs_brief` and `pg dump summary` need `pg dump`, `pg ls degraded …` needs `pg ls`, `osd pool ls detail` needs `osd pool ls` and `df detail` needs `df`. Monitor and manager commands are allowed separately:

> **Warning:** `ceph auth get-or-create` makes a key. Whoever can read its keyring file can run every command its capabilities allow, from any computer that reaches the monitors. Keep the file readable only by the account that runs `ceph` (mode 0600 or 0640 with its group).

```sh
ceph auth get-or-create client.omniview-ro \
  mon 'allow command "status", allow command "health", allow command "osd dump", allow command "osd crush dump", allow command "osd tree", allow command "osd pool ls", allow command "osd erasure-code-profile ls", allow command "osd erasure-code-profile get", allow command "config dump", allow command "osd metadata", allow command "mon dump", allow command "mgr dump", allow command "fs dump", allow command "versions", allow command "log last", allow service mon r' \
  mgr 'allow command "osd df", allow command "pg dump", allow command "pg ls", allow command "df", allow command "osd pool stats", allow command "osd pool autoscale-status", allow command "balancer status", allow command "progress json", allow command "device ls", allow command "crash ls"'
```

`cephcmd.Capabilities()` produces these two lists from the table, and a refused read names the capability it needs. `allow service mon r` is the smallest right that lets the user subscribe to the monitors' maps: monitors refuse the subscription without a read right on `mon`, and without it every manager command hangs (seen on Tentacle 20.2). **It is more than the table.** The user can also read `log last … audit` (the audit log: the commands other users ran, with their arguments, such as the values of `config set`), `report`, `mon metadata` and `node ls`. The plugin runs `log last` only for the cluster channel at the info level, keeps only its health lines and the lines that mark an OSD down or booted and never runs the others, but whoever holds the keyring can: treat it as a secret that may read the audit log. The user cannot change anything, and cannot read `config-key` or `auth` (checked against a Tentacle cluster).

A cluster is identified by its `fsid`. The plugin states it as the link key `ceph.fsid` of the connection and of the cluster record; a host holds `ceph.host` (`<fsid>/<host>`, the CRUSH host bucket's name) and a pool `ceph.pool` (`<fsid>/<pool>`). An RBD image that the storage explorer read is a record of `ceph::v1::RBDImage` with the key `ceph.rbd.image` (`<fsid>/<pool>[/<namespace>]/<image>`); only the images that a page or an agent read are records, and each names its pool by the key `ceph.pool` ("uses"). The host finds those records, and the buckets and S3 users that a page read, in its search while a page of the kind is open. The storage kinds are not recorded in the graph history: their lists are partial by nature (only what the pages read, and nothing before a page opened), and Omniview 0.37.0 would say "Starting graph recording" stopped, with the kind "incomplete", at every start if one of them declared a relationship. The Proxmox VE plugin states them from 0.5.0 (not released yet; 0.4.0 states none): its Ceph cluster holds `ceph.fsid` and its Ceph pools hold `ceph.pool`, its nodes name `ceph.host` ("Manages") and its RBD storages name `ceph.pool` ("Backed by"). A Proxmox VE node then shows the Ceph host of the same name under "Manages", and an RBD storage its Ceph pool under "Backed by"; the host opens the Ceph plugin's CRUSH map at that host. The Ceph plugin's own pages do not list the Proxmox VE records: they have no tab of related records.

Absent, denied, stale and zero are different things everywhere: a part that the cluster refused is `denied`, one that the release does not have is `unsupported`, one not read yet is `pending`, one whose last read failed is `stale` (it keeps older data, with its time) or `failed` (no data), and a zero is a measured zero.

**How it refreshes.** `ceph status` has its own lane and runs every 10 seconds; the first snapshot is published right after it, so a connection starts in seconds and the other parts follow. Over SSH (plain and `cephadm`) the commands of one pass run one after the other in one SSH session instead of one session each, and the first full read uses two such sessions, one for the monitor parts and one for the manager parts; each command keeps its own time limit, size limit, exit status and read time, a command that hits its limit ends its session and the rest follows in a new one, and there are never more than 3 `ceph`, `rbd` or `radosgw-admin` processes of the plugin at once on a node (`status`, two batches or a batch and one tool command). A node that cannot run the batch script (no terminal, no room for temporary files) keeps one session per command, and so does a Rook toolbox. A batch writes the answer of each command to a temporary file on the node (created with the node's `mktemp`, mode 0600, unlinked at once, so that nothing is left after a hangup, `^C` or a lost connection), and that is why the one command of the table that is marked `Sensitive`, `config dump`, never goes in a batch: it runs alone in its own session as before, and its answer never touches the node's disk. No other entry of the table is marked sensitive (none returns keys or key-config values); the others contain names and addresses of the cluster, as in any `ceph` output, and are staged like that. A node whose temporary directory is full or unusable is not mistaken for one whose commands time out: the commands run one by one as before, the connection says why it has no batches (`batches_off` in the transport of the cluster record) and the log says it once. If a change is made to the cluster while a pass runs, the pass stops at its next part and starts again once after the last change, so that nothing read before the change is shown after it. A cluster without an active manager (`mgrmap.available` false) does not get the manager commands; their parts say `no_active_manager`. When `status` fails, every part becomes `stale` with the time of its data and the cause, and no prediction is then `verified`. The connection is `lost` when the hosts do not answer, `no_quorum` when `ceph` itself gives up waiting for the monitors (they have no quorum or are not reachable, or `ceph` hangs on the host: it prints the same `timed out` for both), and `no_answer` when the plugin's time limit ends `status` without an answer. When `status` fails for another reason (malformed, refused, too large), the hosts did answer: the connection stays `ok`, and the parts take the cause of that failure. A cluster that answers with another fsid ends the session: reads fail with `CONFLICT` and no data of either cluster is shown.

## Load on the cluster

Besides `status`, a part is read when `status` shows that it changed, and at most once every 30 seconds, longer after a slow or large read (up to 10 minutes). A part that nothing in `status` versions is read on an interval: usage and pool I/O every 30 seconds; autoscale, balancer, OSD metadata and versions follow the OSD map epoch and are otherwise read every 5 minutes; devices and crashes follow the health checks; the stored configuration has no version in `status` and is read every 5 minutes, so an answer that uses it can be up to 5 minutes old and says so in its `data` member. When `status` reports a change of the OSD map, the PG states or the health, those parts are read again after 10 seconds instead, longer after a slow or large read, so that an OSD that just failed shows within seconds. A failed read waits 30 seconds, then twice as long each time, up to 5 minutes; a denied or unsupported one waits 5 minutes. The reads are spread by up to 20 % so that connections do not read in step. The monitor parts are read before the manager parts; after a manager command times out, the other manager parts wait for the next pass, which starts with the ones tried longest ago. Answers that carry no fsid are kept only after `status`, read after them, still reports the cluster's fsid. In the worst case, a cluster whose maps change every few seconds:

| Reads | Commands per minute |
| --- | --- |
| `status` | 6 |
| `status` after a pass, to confirm the fsid (at most 2 per pass) | 12 |
| OSD map on change: `osd dump`, `osd crush dump`, `osd dump`, `osd tree` every 10 s; a read that needed another attempt (the CRUSH map changed meanwhile) waits 2.5 s for each of its commands | 33 |
| PGs, PG details and health on change, every 10 s (`pg ls` of the PGs in a state that can leave objects outside their sets, only while `pg dump pgs_brief` shows one) | 18 |
| 14 other parts, at most 2 reads each | 28 |
| Health lines and OSD down and boot lines of the cluster log (`log last 500 info cluster`, and `log last 10000 …` only when the 500 lines do not date every raised check, flag and down OSD): at the start, and when the raised checks, the flags or the down OSDs change; at most 2 reads of 2 commands | 4 |
| **Worst case** (`cluster.WorstCaseCommandsPerMinute`) | **101** |

No other command runs: there are no on-demand queries. Each `ceph` command costs about one CPU second on the host it runs on (it starts a Python interpreter): measured on a small cluster, 11 commands a minute took 19.4 % of one core on the host, and the monitor 0.7 to 0.8 percentage points of one core more. At most one large read runs at a time for each connection. Object names and configuration values are off until a connection opts in.

## Connections

| Setting | Default | Holds |
| --- | --- | --- |
| Ceph cluster files | `~/.config/omniview-ceph/clusters.yaml` | Direct clusters, strict schema below |
| Proxmox VE cluster files | `~/.config/omniview-proxmox/clusters.yaml` | The file of the Proxmox VE plugin |

A change of a setting loads the connections again; a listed file that does not exist is skipped.

**Both files use the same `ssh` section.** It is the shared section of the Proxmox VE plugin (`user` is required; `port`, `agent`, `identity_files`, `ssh_config`, `known_hosts_files`, `host_keys` and `nodes` with `address`, `port`, `user`, `alias`, `jump`). It is decoded strictly, by the same code: an unknown key, a duplicate or a wrong type is an error that names the line, and the old `identity_file` key is one of them. A cluster without an `ssh` section is listed and starts with a message that says exactly that; nothing is contacted. A cluster whose section is refused is listed too, and the connection says why.

**Proxmox VE file.** Only `id`, `name`, the host of `url` and the `ssh` section are read. The plugin dials only what the file names as a node of the cluster: the nodes of `ssh.nodes`, and the host of `url` when it is a name (`pve1.lan` is the node `pve1`). When `url` holds an address (`https://10.0.0.5:8006`, or a port forward such as `https://127.0.0.1:28006`) and `ssh.nodes` names nodes, only those are dialled; an address with no `ssh.nodes` is dialled as `n1`; a loopback address or `localhost` with no `ssh.nodes` is never dialled, and the cluster says to name its nodes under `ssh.nodes`. The host-key dialog says where each address came from (`ssh.nodes.<node>.address`, or the host of the url). A cluster gets the connection id the Proxmox VE plugin gives it, so Omniview shows one cluster. The API token of that file is never read into a value of this plugin and never used. Minimal example, in the file of the Proxmox VE plugin (the plugin adds nothing else to it):

```yaml
clusters:
  - id: home
    url: https://pve1.lan:8006
    token_id: root@pam!omniview        # not read by the Ceph plugin
    token_secret: ...                  # not read by the Ceph plugin
    ssh:
      user: root
      host_keys:
        pve1: ["ssh-ed25519 AAAA... root@pve1"]   # or approve the key on the Clusters page: Check host key
      nodes:
        pve2: {address: 192.0.2.12}    # tried after pve1 when pve1 does not answer
```

**A cluster in both files.** Changes, block images and S3 need an entry in the plugin's own file, also for a Proxmox VE cluster. Give that entry the `id` it has in the Proxmox VE file: it then replaces that one in this plugin, whole, and the cluster is listed once. Nothing is taken over from the Proxmox VE entry, so the own entry needs its own `hosts` and `ssh` section. The Proxmox VE plugin keeps reading its file as before. An `id` of the own file holds only lower-case letters, digits, `-`, `.` and `_` (at most 63): a Proxmox VE id with other characters must first be changed in the Proxmox VE file. The same `id` in two files of one kind is an error. While an own file cannot be read or has an error, its clusters and those of the Proxmox VE files do not start, because the plugin cannot know which entries it replaces.

With two different ids the cluster is listed twice, and the connection that starts second finds the fsid already connected and does not start (`CONFLICT`, naming the other connection): one cluster is not read twice.

**Own file** (direct clusters: cephadm, manual packages). Every field that is not listed is an error. A minimal example:

```yaml
clusters:
  - id: lab
    hosts: [ceph1.lan, ceph2.lan]
    ssh:
      user: ceph-ro
```

All fields:

```yaml
clusters:
  - id: lab                       # required: lower case letters, digits, '-', '.', '_'
    name: Lab                     # optional
    fsid: 6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11   # optional: refuse a cluster that answers with another one
    sensitive: false              # optional: show the values of the stored configuration (secret options stay hidden)
    changes: false                # optional: offer the guarded changes, see "Changes"
    hosts: [ceph1.lan, ceph2.lan] # required unless run.mode is rook: the nodes to run ceph on, in the order they are tried
    ssh:                          # the shared section, see above
      user: ceph-ro
      identity_files: [~/.ssh/id_ed25519]
      host_keys: {ceph1: ["ssh-ed25519 AAAA..."]}
    run:
      mode: plain                 # plain (default), cephadm (`cephadm shell`) or rook
      user: omniview              # cephx user, as `--id`; client.admin when absent
      change_user: omniview-rw    # changes: true only: the cephx user of the changes; user when absent
      cluster: ceph               # plain only: `--cluster`
      rook:                       # rook only, see "How `ceph` is run in a Rook cluster"
        kubeconfig: ~/.kube/config  # required: no default, not even $KUBECONFIG
        context: prod             # required
        namespace: rook-ceph      # default rook-ceph
        deployment: rook-ceph-tools  # default rook-ceph-tools; or selector: <label selector of the toolbox pods>
        container: ceph           # optional: the pod's default container when absent
```

Object names and configuration values are sensitive: they stay off until `sensitive: true`, which only this file can give. A connection without a pinned `fsid` learns it on its first start and refuses a different cluster afterwards. A connection carries no secret and no path of a key; the files the section names are read when a connection starts. A Rook cluster has no `hosts` and no `ssh` section; the path of its kubeconfig is not part of the connection either.

## How `ceph` is run over SSH

- **Nodes.** The nodes are the `hosts` of the cluster in the order the file lists them (for a Proxmox VE cluster: the host of its `url` when that is a name, see above), then the nodes that only `ssh.nodes` names, by name. A host is named by its first label in lower case (`ceph1.lan` is `ceph1`); an address, or a name that is not a valid label, is named by its position, `n1`, `n2`. These names are what `ssh.nodes` and `ssh.host_keys` use, and what the dialog shows.
- **One connection.** One SSH connection to one node is kept for the life of the connection; the refresh, the analyses and the actions share it, each command in a session of its own. The node that runs `ceph` is shown on the cluster record (`transport.node`) and in the connection facts (`ceph.node`).
- **Failover.** When the node does not answer (network, jump host, a connection lost), the next node is tried, round the list once; the node that answers stays in use. A refused host key, a refused login, a mistake of the section and a node that is in another cluster (its `fsid` differs) are not reasons to try the next node: the person must see them. After every node failed, the next attempt waits, 1 s doubling up to 30 s.
- **Commands.** Only the commands of the table, with typed parameters: the complete argument vector is compared with what the typed constructors of the table build (extra arguments, other orders and other values are refused), passed to `sshshell` as arguments and never as a shell string. `plain` runs `ceph [--cluster c] [--id u] --connect-timeout 15 <command> --format json`, where 15 s is below the time limit of every command, so that monitors without quorum give Ceph's own answer (exit 1, "timed out") instead of the limit ending the command; `cephadm` runs `cephadm shell [--fsid f] -- ceph [--id u] ...`. The session has a terminal, so that cancel, a timeout or the output limit hang up on the node and the command ends there; output above the limit is refused while it streams, standard error is kept apart (at most 64 KiB), and the exit status is the command's.
- **Ending a command.** A command that is cancelled, times out, exceeds its output limit or whose connection is stopped ends on the node too, with what it started: the script runs `ceph` as a background job in a group of its own and waits for it; the plugin sends ^C on the terminal, closing the session hangs up on it, and a watcher in the script (shell only, no `timeout` program needed) ends the command when a limit a little above the plugin's own is reached, which covers a network that went away without a reset. A key with the `no-pty` option, or `PermitTTY no`, is refused with its own message: the plugin needs the terminal. At most four commands run at once on the connection, because sshd allows ten sessions per connection (`MaxSessions`); a node that still refuses one says so in its own message. Checked against OpenSSH with `ash`, `bash`, `zsh`, `fish` and `tcsh` as the login shell (before the watcher replaced `timeout -k`) and against the sandbox cluster; `cephadm shell` (the container must end too) has not been run.
- **Host keys.** A key that no `known_hosts` file and no pin holds is refused and offered to a person: **Check host key** on the Clusters page (and the SSH host key button of a cluster's pages) opens the same dialog as the Proxmox VE plugin (the address and where it came from, the fingerprint, where it will be written, how to compare it on the node itself) and approves exactly the key that was offered, after the window's own confirmation. While a key waits, the focus is on Cancel, never on Trust. The actions (`ssh-state`, `ssh-check-host-key`, `ssh-trust-host-key`, and `start-failures`, which gives the last failed start of each cluster) are hidden from menus and the palette and never offered to an agent. A changed, revoked or refused key is shown and never approved.
- **A start that fails.** The window replaces the words of some classes by its own ("Access denied", "The provider could not complete the operation") and drops a reason that names a file in the home directory. A failed start therefore reaches the window as a connection error with the plugin's sentence and its advice in one message, and the Clusters page reads the whole reason, with its title and advice, from `start-failures`.
> **Warning:** The command below makes a key; keep its keyring file readable only by the SSH account, as it does.

- **An SSH account that is not root.** `ceph` needs a keyring that the account can read, and the keyring of `client.admin` is root's. Make a read-only cephx user that may run exactly the commands of the plugin (the text is generated from the table: `go run ./hack/caps <id>`; never `allow r`, which also allows `balancer execute` and the stored secrets). The monitors' caps also hold `allow service mon r`, the smallest right that lets a client subscribe to the monitors' maps (without it every manager command waits for ever). It reaches beyond the plugin: the user can read the audit log (`log last … audit`, with the arguments of old commands), `report`, `mon metadata` and `node ls`. The plugin never runs them (it reads `log last` of the cluster channel only); keep the keyring secret all the same. The plugin never reads or shows a keyring.

  ```sh
  # on a node, as root; the key file must not be readable by others for a moment either
  (umask 077; ceph auth get-or-create client.omniview mon 'allow command "status", allow command "health", allow command "osd dump", allow command "osd crush dump", allow command "osd tree", allow command "osd pool ls", allow command "osd erasure-code-profile ls", allow command "osd erasure-code-profile get", allow command "config dump", allow command "osd metadata", allow command "mon dump", allow command "mgr dump", allow command "fs dump", allow command "versions", allow command "log last", allow service mon r' mgr 'allow command "osd df", allow command "pg dump", allow command "pg ls", allow command "df", allow command "osd pool stats", allow command "osd pool autoscale-status", allow command "balancer status", allow command "progress json", allow command "device ls", allow command "crash ls"' -o /etc/ceph/ceph.client.omniview.keyring)
  chgrp <ssh user> /etc/ceph/ceph.client.omniview.keyring && chmod 0640 /etc/ceph/ceph.client.omniview.keyring
  ```

  Then set `run: {user: omniview}` in the cluster's entry. On Proxmox VE two more steps are needed, because its `ceph.conf` is root's and names the keyring of every client under `/etc/pve/priv`: add `[client.omniview]` with `keyring = /etc/ceph/$cluster.$name.keyring` to `/etc/pve/ceph.conf`, and give the SSH user its own `~/.ceph/ceph.conf` with the `fsid` and `mon_host` of the cluster and the same `[client.omniview]` section. The error of a refused account says what is wrong in one message; the commands are here.

## How `ceph` is run in a Rook cluster

A cluster with `run: {mode: rook}` needs no SSH and no Proxmox VE: the plugin runs `ceph` in a pod of the toolbox deployment, through the exec API of Kubernetes, with the same guarantees as over SSH.

- **Kubernetes access.** Only the kubeconfig that `run.rook.kubeconfig` names is read (`~/` is the home directory; `$KUBECONFIG` and `~/.kube/config` are not used unless named), and only the context that `run.rook.context` names. It is read again whenever the toolbox is searched, so a new login is picked up. A login program of the kubeconfig (an `exec` plugin such as `aws eks get-token` or `kubelogin`) runs as it does for kubectl, without a terminal: a program that needs one to log in fails with "No login", and a login in a terminal (`kubectl --kubeconfig … --context … get pods`) fixes it. What the login program writes to its standard error goes to the log of the host, not to the person: a device code or a login link that it prints is not shown, so log in once in a terminal instead. The plugin uses client-go in its own process; no `kubectl` is needed. A context with `insecure-skip-tls-verify` works, and the Overview's card warns that the certificate of the API server is not checked (`transport.insecure_tls`).
- **The pod.** The pods of the deployment (`run.rook.deployment`, found by the replica set the pod belongs to, so no right on deployments is needed) or of a label selector (`run.rook.selector`) are listed; the first one by name that runs, is ready and answers `ceph status` is used, in `run.rook.container` or the default container of the pod. A pod with the labels of the toolbox that cannot be one is passed over for the next: the command does not start in it (an image without `sh`), it has no `ceph` (exit 126 or 127), its `ceph` refuses the cephx user or has no keyring, or it reaches another cluster than the fsid of the connection. When no pod is left, the error names the first such pod and why ("pod X is not a toolbox: …"); a command that fails inside a pod is never reported as an API server that does not answer. A pod that is deleted or replaced, or whose container restarts while a command runs, is noticed: the command is asked once more in the pod that is ready then, and when none is ready yet the run fails with that reason and a later one uses the new pod. The pod in use is the cluster record's `transport.node` (with `transport.via: kubernetes`) and the connection fact `ceph.node`.
- **Commands.** The same table, refused before any request when the vector is not one of its commands. The exec request carries the same fixed script and the command as its argument vector, word by word: the pod runs it without a shell in between, and no shell string is built from data. The exec has a terminal: a command that is cancelled, times out, exceeds its output limit or whose connection is stopped gets ^C on it and ends in the pod with what it started; the watcher of the script ends it after a limit a little above the plugin's own when the API server went away and nobody can send ^C. Exec goes over WebSocket, and over SPDY when the API server does not offer WebSockets or refuses them (see the Role below); after one refusal the runner uses SPDY at once. At most four commands run at once.
- **Errors.** Each says what to do: no kubeconfig, not a kubeconfig, no such context, login refused (401) or no login (the login program failed), certificate not trusted, not permitted in Kubernetes (403, with the right that is missing), no toolbox (no pod of the deployment or selector), not a toolbox (a pod with its labels that cannot run `ceph`, with the reason), toolbox not ready (with the phase or the reason of its container), toolbox pod gone, and Kubernetes API not reachable. A Kubernetes API that does not answer is a lost connection (`lost`); a toolbox whose `ceph` cannot reach a quorum is `no_quorum`, as on SSH. `ceph` that refuses the cephx user of the toolbox, or a container without `ceph`, has its own message. After a failure the next search waits, 1 s doubling up to 30 s. No message quotes a text of client-go, of its kubeconfig loader or of Go's HTTP client: those repeat values of the kubeconfig (a proxy-url with its password, the address of the server with a token in it). Each message is the plugin's own words with typed facts only: the kind of fault (refused, timeout, name not found, reset, TLS handshake, certificate), the HTTP status, the API server as scheme, host and port, the name of the context and the path of the kubeconfig, and a `kubectl` command, quoted for a POSIX shell, that shows the whole reason in a terminal. A waiting container is named by its one-word reason (such as `ImagePullBackOff`) only. The pod in use is the connection fact `ceph.node`, read again when the runner moves to another pod (or, over SSH, to another node).

**Least rights.** The toolbox of Rook (`rook-ceph-tools`) holds the keyring of `client.admin`, which can change and delete everything. To read with the capabilities of the table instead, create a `CephClient` and run a small toolbox of your own that mounts its key; then point `run.rook` at it with `run.user` set to the name of the client. The `CephClient` and the toolbox below were tested with Rook v1.21.5 in external mode against a Tentacle cluster: the client became ready with exactly these capabilities, Rook keeps its key in the secret `rook-ceph-client-<name>` under the key `<name>`, and the toolbox read the cluster while writes and `config-key` were refused. The CRDs of Rook v1.21.5 do not install on Kubernetes 1.31 as they are: two of their validation rules must be removed first. A full Rook with its own OSDs was not tested.

```yaml
apiVersion: ceph.rook.io/v1
kind: CephClient
metadata: {name: omniview, namespace: rook-ceph}   # Rook keeps its key in the secret rook-ceph-client-omniview
spec:
  caps:
    mon: 'allow command "status", allow command "health", allow command "osd dump", allow command "osd crush dump", allow command "osd tree", allow command "osd pool ls", allow command "osd erasure-code-profile ls", allow command "osd erasure-code-profile get", allow command "config dump", allow command "osd metadata", allow command "mon dump", allow command "mgr dump", allow command "fs dump", allow command "versions", allow command "log last", allow service mon r'
    mgr: 'allow command "osd df", allow command "pg dump", allow command "pg ls", allow command "df", allow command "osd pool stats", allow command "osd pool autoscale-status", allow command "balancer status", allow command "progress json", allow command "device ls", allow command "crash ls"'
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: omniview-ceph-toolbox
  namespace: rook-ceph
  labels: {app: omniview-ceph-toolbox}
spec:
  replicas: 1
  selector:
    matchLabels: {app: omniview-ceph-toolbox}
  template:
    metadata:
      labels: {app: omniview-ceph-toolbox}
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      terminationGracePeriodSeconds: 5
      securityContext: {runAsUser: 167, runAsGroup: 167, fsGroup: 167, runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: ceph
          image: quay.io/ceph/ceph:v20
          command: [/bin/bash, -c]
          args:
            - |
              set -e
              hosts=$(sed 's/[a-z0-9_-]*=//g' /etc/rook/mon-endpoints)
              printf '[global]\nmon_host = %s\n[client.omniview]\nkeyfile = /etc/omniview/key\n' "$hosts" > /etc/ceph/ceph.conf
              trap 'exit 0' TERM INT
              sleep infinity & wait
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
          resources:
            requests: {cpu: 10m, memory: 64Mi}
            limits: {memory: 256Mi}
          volumeMounts:
            - {name: conf, mountPath: /etc/ceph}
            - {name: tmp, mountPath: /tmp}
            - {name: run, mountPath: /var/run/ceph}
            - {name: mons, mountPath: /etc/rook, readOnly: true}
            - {name: key, mountPath: /etc/omniview, readOnly: true}
      volumes:
        - {name: conf, emptyDir: {medium: Memory, sizeLimit: 1Mi}}
        - {name: tmp, emptyDir: {medium: Memory, sizeLimit: 16Mi}}
        - {name: run, emptyDir: {medium: Memory, sizeLimit: 1Mi}}
        - name: mons
          configMap: {name: rook-ceph-mon-endpoints, items: [{key: data, path: mon-endpoints}]}
        - name: key
          secret: {secretName: rook-ceph-client-omniview, defaultMode: 0440, items: [{key: omniview, path: key}]}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: omniview-ceph, namespace: rook-ceph}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: omniview-ceph, namespace: rook-ceph}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [get, list]
  - apiGroups: [""]
    resources: [pods/exec]
    verbs: [create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: omniview-ceph, namespace: rook-ceph}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: omniview-ceph}
subjects:
  - {kind: ServiceAccount, name: omniview-ceph, namespace: rook-ceph}
```

```yaml
clusters:
  - id: prod-ceph
    run:
      mode: rook
      user: omniview
      rook: {kubeconfig: ~/.kube/omniview-ceph.yaml, context: prod-ceph, deployment: omniview-ceph-toolbox}
```

The toolbox runs as the `ceph` user with a read-only root, no capabilities and no service account token; it writes its `ceph.conf` from Rook's mon endpoints when it starts (restart it after the monitors move). Give the plugin a kubeconfig for the service account `omniview-ceph` (for example with a token from `kubectl -n rook-ceph create token omniview-ceph`), and nothing else: the Role allows `get` and `list` on pods and `create` on `pods/exec` in that namespace only. **`create` on `pods/exec` lets whoever holds the kubeconfig run any program in any pod of the namespace**, not just `ceph` in the toolbox, with the rights of that pod; the cephx caps then bound what that toolbox can do to Ceph, and the plugin itself runs only its table. Use a namespace of its own for the toolbox when the other pods of `rook-ceph` (the operator, the monitors, with their keyrings) must stay out of reach: a Role cannot name single pods for exec by label. Before Kubernetes 1.35 an exec over WebSocket is authorized as `get` on `pods/exec`; with the Role above it is refused and the plugin uses SPDY, which `create` allows. `get` on `pods/exec` would let it use WebSocket and gives no more than `create` already does.

What else these rights mean:

- **`list` on pods shows every pod of the namespace whole**: images, commands and arguments, and the literal values of their environment variables (a value that a pod takes from a secret or a config map is shown as that reference, not its content). Another reason for a namespace that holds only the toolbox.
- **They cannot be narrowed to the toolbox.** A Role limits `get` and `create` to pods by name (`resourceNames`), but the pods of a deployment get a new name on every start, and `list` by label, which the plugin needs to find the pod, cannot be limited by name or by label. The namespace is the only bound.
- **Whoever can create pods in that namespace can pose as the toolbox.** The plugin takes a pod for the toolbox by what the pod itself says: its labels and, for a deployment, its owner reference to the deployment's replica set, both of which whoever creates the pod writes. It uses the first such pod, by name, that is ready and answers `ceph status` with the fsid of the connection. A pod made that way receives the commands and can give false answers with the right fsid. That person can also mount the key of the `CephClient` and read the cluster directly, so the plugin adds no new right; but its answers are only as true as the namespace is closed: let only the administrators of the cluster create or change pods, replica sets and deployments there.

## Checks

The plugin ships 20 checks (`checks/ceph.yaml`), so that what it knows to be wrong is a finding in Omniview's Problems, on Home and on the pages and rows of the cluster, host, OSD and pool: data that clients wait for, unfound or damaged objects, paused I/O, maintenance flags left set, recovery that stops at a full OSD, a rule that cannot place every copy, a host or an OSD that is down, full and nearly full OSDs and pools, pools with one copy or `min_size` 1, pools that depend on the disks of one host, leftover upmap entries, and every other health check that Ceph raises, by its severity. A host that is down holds its OSDs under it.

The checks read facts that the plugin computes from what it reads anyway; the only read they add is the health lines of the cluster log, which say when a check was raised or a flag set. A check whose data is not fresh cannot tell, and its finding stays open as not confirmed. A health check that is muted in Ceph is left alone. Each fix is a page of steps (`docs/checks/`): the read-only commands first, then what a person does, with a warning before each step that can harm. `checks/README.md` says from when each check counts, what causes what, and what is left out.

The Overview's **Next actions** stay the lead on the Overview: they carry the commands to copy, the evidence and the notes of the analysis, and they are there when checks are off for a connection. The findings are the same knowledge in Omniview's own places, where they have a life: since when, not confirmed, snoozed and resolved.

## Accepted risks

A risk of the design can be a choice: a CRUSH rule that spreads copies over OSDs and not over hosts, a pool with one copy or `min_size` 1, a cluster of one host, leftover upmap entries. Such a next action has **Accept…**, for this risk, for its rule, or for every rule of that failure domain, with an optional note. It then leaves the next actions and the headline of the cluster, and its check is clear, so it leaves Omniview's Problems too. A line on the Overview counts what is accepted and takes it back.

- **It comes back when it is worse than on the day:** another host, a changed rule, a weaker failure domain or a worse loss, and for a single risk also a new pool. An accepted rule covers its new pools; the line names them until they are confirmed. More data or more placement groups alone bring nothing back.
- **A fault is never hidden:** OSDs and hosts that are down, degraded, unfound or damaged data, full OSDs, stopped I/O, flags and Ceph's own health checks have no **Accept…** and are told as before. So are the simulator, the pool pages and what a pull does.
- **It is kept by fsid** in `~/.config/omniview-ceph/accepted/<fsid>.yaml`, which a person can read, edit and remove. A file that cannot be read accepts nothing, and the Overview says why. Nothing is written to a cluster file or to the cluster.
- **Omniview's own ways** (snooze, mute) are for one finding or for some time, and only in Problems. Use **Accept…** for a decision about the design.

Agents read what is accepted (`ceph_next_actions`) and cannot accept.

## Resource types

Every type states the fsid as its environment (`ceph.fsid.v1`, strong and exclusive), so history follows a cluster across connections. The lists come from the newest snapshot of the cluster, which is read at an interval; a watch sends the records that changed and the ones that appeared or went, and nothing for a snapshot in which a kind did not change.

| Type | Id | Link keys |
| --- | --- | --- |
| `ceph::v1::Cluster` | fsid | holds `ceph.fsid` |
| `ceph::v1::Host` | host name | holds `ceph.host` |
| `ceph::v1::OSD` | `osd.<n>` | |
| `ceph::v1::Pool` | pool id | holds `ceph.pool` |
| `ceph::v1::CrushBucket` | CRUSH bucket id | |
| `ceph::v1::CrushRule` | rule id | |
| `ceph::v1::PlacementGroup` | pg id; the list holds the problem PGs only, a get finds any PG | |
| `ceph::v1::Monitor`, `Manager`, `MetadataServer` | name | |
| `ceph::v1::Filesystem` | name | |

A key is written only when the SDK's kind accepts the value: a host bucket named by a fully qualified name has no `ceph.host`. Relationships: OSD is a member of its host, a pool uses its CRUSH rule, a bucket is a member of its parent, a PG is a member of its pool, a metadata server is a member of its file system, a file system uses its pools.

**Absent, denied, stale and zero.** A member that the cluster did not report is absent, never zero. A kind whose part has no data has no list: the read says `FORBIDDEN` with the command that was refused, `UNSUPPORTED` for a command the release or an unloaded module lacks, or `UNAVAILABLE` for a part that was not read yet. A part that failed after it had data keeps that data, and the `unread` member of each record names the parts that are not fresh, with the time of their data. A part is `ok` only when it was read after the last interruption of the connection or the manager and at the version that the newest `status` reports; otherwise it is `stale` with the cause `interrupted` or `changed`. The cluster record also holds `data_as_of` (the snapshot time to the minute, so that the record of a quiet cluster does not change with every read), the state of every part with its cause (`connection_lost`, `no_quorum`, `wrong_cluster`, `no_active_manager`, `changed`, `interrupted`, `denied`, `unsupported`, `not_found`, `timeout`, `too_large`, `malformed`, `inconsistent`, `failed`) and, for a part that is not ok, the time of its data, the connection (`ok`, `lost`, `no_quorum` or `mismatch`, since when) and the manager (`ok`, `none` or `unknown`). The placement group list holds at most the first problem PGs; when it is cut, its count is the real total and its coverage is partial.

## Metrics

Finite metrics of the newest snapshot, with the time the cluster was read, in the `current` shape only: the plugin keeps no history. Cluster: raw capacity, used and available, stored by clients, client read and write throughput and IOPS, recovery throughput and objects, the degraded and misplaced fractions. Pool: stored, used, available, objects, used fraction, read and write throughput and IOPS. OSD: size, used, available, utilization, placement groups. A value that Ceph did not report is `missing`; a refused part is `denied`. OSD latency is not offered: no command of the table reads it.

## Changes

> **Warning:** The key of the change user can stop all I/O of the cluster. `ceph osd out any` marks every OSD out at once, and the key may remove every upmap entry and set or clear six flags. Ceph's capabilities cannot limit that: they allow a command, not its arguments. Keep its keyring only on nodes where only root can read it (the commands below write it with `umask 077`), and do not copy it anywhere else.

A connection whose entry in the plugin's own cluster file says `changes: true` offers three changes, to people only (no agent is offered them, and no check runs them on its own):

| Change | Action | Undo |
| --- | --- | --- |
| Set or clear a cluster flag: `noout`, `norebalance`, `nobackfill`, `norecover`, `noscrub`, `nodeep-scrub` (never `pause`, `nodown`, `noup`, `noin`) | `set-flag`, `unset-flag` on the cluster | the other one |
| Mark one or several OSDs out or in | `out-osds`, `in-osds` on the cluster (`osds`), `out`, `in` on an OSD | the other one |
| Remove the upmap entries that name OSDs that do not exist and are proven to have no effect | `remove-upmap-leftovers` on the cluster | none: Ceph does not take such an entry back |

Without `changes: true` no change is offered, the plugin refuses one that is asked for anyway, and its runners refuse every command of the change table before anything leaves the computer. The Proxmox VE plugin's file never gives the opt-in. The plugin reads the entry from the file again before it offers, plans or runs a change: once `changes: true` is removed, or `run.change_user` changed, a connection that runs already offers nothing and refuses every change; so does a file that cannot be read.

**Dry run.** Each change says first what it does, in words and numbers: for an out, how much data moves in how many placement groups, as "about X, at most Y": about is the mean group of each pool, at most is the real use of the OSDs that go out (data, BlueStore metadata and allocation) over the groups they hold, and that larger figure decides the fill of the OSDs afterwards, which OSDs pass nearfull, backfillfull or full, which groups CRUSH cannot place, and whether Ceph keeps the OSD out; for an in, what moves back; for a flag, what stops and what no longer protects, the other flags that are set and since when (the cluster log), and for clearing `noout` while OSDs are down, which of them Ceph then marks out and what moves, with the fill judged as for an out. The plugin refuses, and says why: an out or in that would leave an OSD at backfillfull or full (recovery would stop half way), stop the I/O of a placement group, or leave groups that CRUSH cannot place elsewhere; an out of an OSD that is down unless the disk verdict says that its groups keep min_size good copies elsewhere; an out whose prediction is not verified against the cluster or whose data are not current; an out or in while the full ratios are out of order (backfillfull at or above full, or nearfull above backfillfull); an out in stretch mode or with a stretch pool, which the plugin does not judge; a flag that is set already or not set. When an OSD ends above nearfull by the upper estimate, the dry run says that larger groups can stop backfill at backfillfull. An in says when an OSD is down (data moves to it once it starts) and when Ceph predicts its device to fail. The upper estimate can still be low for one OSD that takes larger groups than the mean of what it receives from; the plugin does not know the size of each group, and the margin is Ceph's own: backfill stops at backfillfull, below full. The dry run also asks the change gate (see "What a change can do at most") on the cluster as it is at that moment, and shows what the gate would refuse in the gate's own words, from the same function: an out while data still moves or within 60 s of the last in or out, fewer than 75 % of the OSDs in, OSDs of two failure domains, a third flag that holds data back. A change is not offered and then refused for a limit the dry run did not tell; the gate judges again right before the write, and a refusal then means the cluster changed in between.

**Conflict.** The dry run has a revision: a hash of the change itself (the action, its flag or its sorted OSD ids) and of the facts it used, which are the flags, the CRUSH version, the full ratios, the state of every OSD (uuid, up, in, destroyed, reweight: an OSD made again under its id is another one) and the size, min_size, rule, pg_num and pgp_num of every pool, plus the entries that a removal names. The OSD map epoch is not among them: it moves with every backfill. A revision passes only a run of the same change. A run reads the OSD map again with a direct `osd dump` right before the write and writes nothing when one of those facts changed, and says which. Ceph takes no condition with these commands, so what changes between that read and the monitor's processing of the command (one round trip, about a second) is not caught. The balancer's own upmap entries and `pg_temp` are not pinned.

**Outcome.** After the write the plugin reads the OSD map again, also when the caller went away. It says `done` only when that read shows the change, `refused` (nothing was changed) only when nothing was sent or Ceph refused it and the read shows the cluster as before, and otherwise that the outcome is not known, with what the read shows. A command whose answer was lost is never sent again. An out or in of several OSDs names each one when only some show the change. One change runs at a time on a connection; a second press while one runs, or one with the revision of a change that was made since, changes nothing. Two computers, or two Omniview processes, are not serialised: each holds its run to its own dry run, and a change by the other that lands between the read before and the write is not caught. When the read after the write shows such a change, the answer says so, judges an out together with the OSDs the other marked out (what the dry run would have refused), and gives the way back. Right after its own change a connection waits up to 30 s for the read that shows it before the next dry run. A finished change names its undo and offers it.

**Who else can undo it.** Rook's operator manages its cluster and can revert a change: it sets and clears flags itself during updates. cephadm marks OSDs out and in while it removes them and sets flags during upgrades. Proxmox VE's Ceph panel has the same flags and In and Out buttons. The balancer in upmap mode writes upmap entries of its own. A flag that stays set for two hours is told by the check `flag-left-set`, whose fix clears it for the six flags above; for the others only the manual steps are offered.

**The cephx user of the changes.** A separate user is recommended: `go run ./hack/caps omniview omniview-rw` prints the warning above and the commands, to run as root on a node, that create the read-only user and the change user, each with a keyring that only root can read (`umask 077` in a subshell). The change user's capabilities are `osd set` and `osd unset` with the six flags, and `osd out`, `osd in`, `osd rm-pg-upmap`, `osd rm-pg-upmap-items` and `osd rm-pg-upmap-primary` with any arguments: that is more than the plugin sends. The plugin names each OSD by its number and removes only the entries its dry run lists, but the key permits `osd out any` and the removal of every upmap entry. Put its keyring where `ceph` finds it on the node (Proxmox VE: `/etc/pve/priv/ceph.client.omniview-rw.keyring`, root's) and name it as `run.change_user`; the SSH account of the connection then has to be root. Whether the user may run a change cannot be known before it runs: a refusal by Ceph is told as not made only after the read shows the cluster as before.

## What a change can do at most

Every write goes through one gate in the plugin (`pkg/cephgate`), whatever the page, the host or an agent asked for, and whatever the dry run said. The gate reads the cluster again right before the write and refuses, with a plain reason and nothing sent, what is over these limits:

| Limit | Number |
| --- | --- |
| OSDs in one out or in | 4. A host with more OSDs is drained in steps of 4. The gate judges the whole change, then sends it one OSD at a time: before each OSD it reads the cluster again and judges it with a new one-use approval. The OSDs that this change already took out do not count as data that somebody else moves; any other change of the OSD map since its first OSD (an out or in by somebody else, a flag, a pool), the kill switch or the removal of `changes: true` stops the rest, and the outcome names which OSDs went, which did not and why, and an OSD whose command was sent but whose answer was lost with what the read afterwards shows of it. The same for an in. |
| A new out while data still moves | Refused while the cluster has degraded or misplaced objects or a placement group that is not active+clean (inconsistent and repair count as not clean), also when no OSD is out. Only an out of OSDs that are all down passes then, to start the rebuild of what they held. |
| Time after an OSD went in or out | 60 s before the next out: the counts of moving data come a few seconds after the map. Both times are the cluster's: the monitors' time of the last in or out (`osd_in_since` of the status) against the managers' time of their statistics (`pg dump summary`); this computer's clock does not count. When the status gives no `osd_in_since`, the time the OSD map last changed (`modified`) stands in. Statistics older than the last in or out refuse the out. |
| OSDs that stay in | At least 75 % of the OSDs, and at least `mon_osd_min_in_ratio` when that is higher; never the last OSD that is in. |
| Device classes and CRUSH roots | Never every OSD of a class or of a root that holds data: an OSD of CRUSH weight 0 does not count. |
| Failure domains | The OSDs of an out (and, while data is missing, the OSDs that are down) lie in one failure domain of each pool's rule: one host for a rule on hosts, one OSD for a rule on OSDs. |
| Pools | An out that leaves a pool fewer places than its `min_size` is refused. Places are counted over the whole rule (failure domains with an OSD that is up, in and of CRUSH weight above 0, as are all the buckets above it), not per placement group. |
| Unfound objects | No out while any object is unfound. |
| Flags | At most 2 of `noout`, `norebalance`, `nobackfill`, `norecover` at once, and never `noout` with `norecover` or `nobackfill`. `noscrub` and `nodeep-scrub` do not count. Clearing a flag is allowed, except `noout` while more than 4 OSDs are down and in: Ceph would then mark them all out. While the flags are over these limits (several processes at once), no out is made. |
| Upmap entries | One entry per command, and only one that names an OSD id that no OSD has (Ceph ignores it, so its removal moves nothing). |

**What the plugin guarantees.** A write exists only as a typed value (one of the six flags, 1 to 4 OSD numbers, one placement group id); no text from a page or the host becomes a command. The gate writes the command itself, reads it back with a parser of its own, and sends it only when both agree; the runner of SSH, cephadm and the Rook toolbox takes a write only with the one-use approval of the gate, which runs out 20 s after the gate began to read; the runner takes it only once it is connected, right before it sends, so that a slow connection or a failover cannot carry an old judgement to the cluster. Its read path refuses every write. `all`, `any`, ranges, names, `--yes-i-really-mean-it` and `--force` are refused wherever they stand. The limits are computed from the cluster as the gate reads it then, not from memory, so a restart of the plugin or a second Omniview sees the same. When the cluster cannot be read, the read is older than the status, the status says otherwise of the last in or out, or of how many OSDs are up and in, when it is read again after the OSD map right before the write (somebody else marked OSDs in, out, up or down meanwhile), the entry of the connection no longer says `changes: true` (read again right before each command leaves, also between the OSDs of one change), the CRUSH map has weight sets (`choose_args`, as the crush-compat balancer writes them, which the gate does not read), no manager is active, a CRUSH rule is of a form the gate does not compute (several `take` steps, MSR rules, stretch mode), or `mon_osd_min_in_ratio` is not a number, the change is not made. `OMNIVIEW_CEPH_NO_CHANGES=1` in the environment of Omniview turns every change off, whatever the cluster file says, also one the gate approved a moment before. Tests in CI (the job "Change safety") hold this: a static analysis of the source, a reviewed list of every command (`hack/changesafety/testdata/commands.golden`), a denylist, fuzzing from the host's input to the command a fake `ceph` gets, an independent judge, and known bad changes that must make them fail. The static analysis judges by type, on every platform of the release: what starts a process or a session (a call, a method or function value, an interface that gives one) only in the files of the runners, no `unsafe`, writes through `reflect` or `go:linkname`, a write only through the gate's ticket and a read only as a vector of the read table, so that a plain list of words cannot be given to a runner. A test reads the workflows: CI fails when the job "Change safety", either of its parts, or the publication's need of it is gone, made optional or skipped. The publication refuses a commit that is not on `main`. What a test cannot hold, the repository settings must: a ruleset on `v*` tags, a protected `release` environment, required checks on `main` and code owners for `.github/`, `hack/` and `pkg/cephgate/` (not set by this repository).

**What it cannot do.**

> **Warning:** The key is not limited by Ceph. cephx cannot limit the arguments of `osd out` or `osd in`: a key with `allow command "osd out"` takes every OSD out with `ceph osd out any`. Whoever holds the keyring file of the change user, or root on a node that has it, can do that and everything else its capabilities allow, without the plugin. The gate limits the plugin, not the key.

- Several Omniview processes (or computers) that write at the same moment are not serialised: Ceph takes no condition with these commands, and the plugin keeps no lock or marker in the cluster. What bounds them: each command is judged on a read of the whole cluster right before it, so a new out waits while any out, by whoever, still moves data. Only a command of another process that read the same state before can come on top: one round of changes by N processes at once takes at most 4 + N - 1 OSDs out (2 processes: 5; 4 processes: 7). That is on top of the OSDs that are already out from earlier changes whose data has settled; over several rounds, outs go on down to the 75 % floor. The rule "one failure domain at a time" holds within one process only: the outs of two processes at the same moment can lie in two failure domains. Flags are judged the same way: each process judges the flags it read, so N processes that set flags at the same moment can leave at most 2 + N - 1 of `noout`, `norebalance`, `nobackfill` and `norecover` set (2 processes: 3; 3 processes: 4, which is all of them), also `noout` together with `norecover` or `nobackfill`. After its write the plugin reads the flags again; when they are over the limits, its answer says so first, names the flags and the one it set, and tells how to clear it. It clears nothing on its own. Until a flag is cleared, every set and out is refused; clearing a flag is always allowed. A test tries every order of the reads and writes of 2 and 4 gates against one model cluster and finds that bound, and no more; another lets somebody else mark one OSD out and another in at every moment of the gates' reads and writes, and no gate that read after it writes. The gate makes that moment short: after it has judged, it reads the OSD map once more and sends only when the OSDs, flags, pools, upmap entries and CRUSH version it judged are unchanged, so what remains is the time between that read and the write, about one `ceph` command (under a second over SSH). After the write the plugin reads the cluster again: when it shows a change by somebody else, the answer says "The cluster changed meanwhile", judges both together and gives the way back, and the next out is refused until the data has settled.
- The gate does not judge what an in moves, or the fill of OSDs; the dry run does, and says it.

**An optional wrapper on the node (not built).** To limit the key itself, the key would not be given to the plugin at all. A small program on each node, run through the SSH account's `authorized_keys` as a forced `command=`, would read `SSH_ORIGINAL_COMMAND`, accept only the command forms of the change table with at most 4 numeric ids, apply the same counts from `ceph status` and `ceph osd dump`, and only then run `ceph` with a keyring that only root and that program can read. Its cost: it must be installed and kept up to date on every node (and has no place in a Rook toolbox pod, where the keyring lives in a Kubernetes secret), each change pays the reads twice, the account can no longer run other commands, and a bug in it is a bug with root's keyring. Without it, keep the change user's keyring readable only by the SSH account, and leave `changes: true` off where no person needs it.

## Read actions

Connection actions that a window and an agent both run. They change nothing, and the commands they suggest are text. Every answer holds `data`: the snapshot time, the oldest read time of the parts it used, the connection state and whether any of them is stale. An answer larger than 512 KiB is refused.

| Agent tool | Action | Parameters |
| --- | --- | --- |
| `ceph_survival` | `survival` | `pool` (optional): what survives the loss of a failure domain, for each pool, and how far to trust it |
| `ceph_next_actions` | `next_actions` | none: what to do next, most urgent first |
| `ceph_explain_osd` | `explain_osd` | `osd` (required): why it is down, out, slow or full, CRUSH path, devices, pools, problem PGs, and its stored configuration (values only with `sensitive: true`) |
| `ceph_simulate_loss` | `simulate_loss` | `mode` (required): `outage` or `permanent`; `osds`, `buckets` or `groups` (sets of OSDs that fail together, such as a shelf): the effect on each pool (`survives`, `io_stops`, `may_lose_data`, `data_lost`, `uncertain`), and for `permanent` what recovery moves and fills, and whether Ceph marks the lost OSDs out by itself (not with `noout`, when a whole subtree of `mon_osd_down_out_subtree_limit` or larger is down, or below `mon_osd_min_in_ratio`). `other_osds_may_be_on_the_disks` (optional, `true` when other OSDs than those named may be on the lost disks, such as OSDs of a shelf that are not placed) is repeated in the answer. For `permanent`, `down_may_need` of a pool counts placement groups that are not active, have unfound objects or have no current state and may need a lost OSD their sets do not name: because a lost OSD is down (named in `osds`), or because other OSDs may be on the disks; such a pool is never `survives`. A placement group that is not clean and keeps too few copies or chunks by Ceph's own account of where its objects are counts in `pgs_lose_data` and the verdict (`data_lost` for `permanent`), not only in `uncertain_all_lost`; `uncertain_all_lost` counts each placement group that is not clean and that the pull verdict of the same OSDs calls `maybe_last`, so the list and the simulator agree. A pool the engine cannot compute is `uncertain`, never safe. One simulation runs at a time for each connection |
| `ceph_locate_pg` | `locate_pg` | `pg` (required): the OSDs of a placement group and how CRUSH chose them |
| `ceph_pool_placement` | `pool_placement` | `pool` (required), `after`, `epoch`: how many placement groups of the pool each OSD holds, 2,000 OSDs per answer; `next_after` starts the next page, and `epoch` of the previous page makes the answer say `epoch_changed` when the pages do not fit together |
| `ceph_shelves` | `shelves` | `osd`, `shelf`, `since` (optional): without `osd` and `shelf` an overview: the hosts whose drives were read or why not, the shelves without their slots, the OSDs not placed, the OSDs that are down or out with the slot of their data drive, and the OSDs that CRUSH puts in another shelf than their disk. `shelf` gives one shelf with its slots, drives and OSDs; `osd` gives one OSD with its slots; `since` (milliseconds since 1970) uses no read of the drives older than that time. Serial numbers and WWNs only with `sensitive: true` |
| `ceph_storage_images` | `storage_images` | `pool`, `namespace`, `search`, `cursor` (all optional): a page of RBD images, `total`, `next_cursor`, and `pending` (headers not read yet: ask again). See [Storage explorer](#storage-explorer-block-images-and-s3-030) |
| `ceph_storage_image` | `storage_image` | `pool`, `image` (required), `namespace`: one image with its snapshots, clones, watchers and used bytes, each part with its own state; watcher addresses only with `sensitive: true` |
| `ceph_storage_buckets` | `storage_buckets` | `search`, `cursor` (optional): a page of 200 S3 buckets with `total`, `next_cursor` and `pending` |
| `ceph_storage_bucket` | `storage_bucket` | `bucket` (required), `tenant`: one bucket, and `public_why` |
| `ceph_storage_s3_users` | `storage_s3_users` | none: the S3 users, with the users right only |
| `ceph_locate_object` | `locate_object` | `pool`, `name` (required), `namespace`: the PG and the OSDs of an object. The name is used for the hash and is not returned or logged. A pool that the placement engine cannot compute is `UNSUPPORTED` with the reason |

## Storage explorer: block images and S3 (0.3.0)

Which RBD images and S3 buckets exist, how big they are, who owns and who uses them. It only reads, and it reads nothing before a person opens its pages (Storage → Block images, S3 buckets, S3 users) or an agent calls its read tool. Two other programs do the reading, each as its **own** cephx user with read-only rights; without that user its part is off, with that reason on the page. They never run as `run.user` or `client.admin`.

```yaml
    run:
      user: omniview          # the read user of ceph, as above
      rbd_user: omniview-rbd  # optional: block images
      rgw_user: omniview-rgw  # optional: S3 buckets (and users, see below)
```

- **Commands.** A table of their own, held to the same rules as the `ceph` table: fixed words, typed options in a fixed order, names from the cluster checked against a strict character set (a name that fails is listed without details), no shell, `--format json`. The runner checks every vector against a closed form of its own, written apart from the table, so that no edit of the table or of its fixed options can widen it: the program (`rbd` or `radosgw-admin`), only the options of its own short list (the three time bounds as a number of seconds, `--rgw_cache_enabled false` and `--rgw_restore_max_objs 0`, the name options `--pool`, `--namespace`, `--image`, `--bucket`, `--tenant`, `--uid` with a name that does not begin with `-`, `--all`, `--long`, `--version` alone, `--format json`), each at most once, and the words of exactly one read of its own list (`metadata get` only with a bucket instance key). The identity is never in the vector: the runner adds `--id` with the user that the cluster file names for the program, once, right before the command, and refuses a vector sent with any other or a second one. A list of refused words is a second net, for the words it names (the closed form refuses every other word anyway): writing verbs and words that print or change a key (`user info`, `key`, `caps`, `subuser`, `role`, `zone get`, which prints the multisite system key, `sparsify`, `suspend`, `rewrite`, `--secret*`, `--access-key*`, `--sync-stats`, `rbd ls -l`), the identity and configuration flags (`--id`, `--name`, `-n`, `-i`, `--user`, `-c`, `--conf`, `--keyfile`, `-k`, `--keyring`, `-m`, `--admin-socket`, `--log-file`) and an option of the gateway's configuration written as `--rgw…=value`. The values of the name options and the bucket instance key of `metadata get` are names, checked by their own form, and never read as words: a bucket called `secret-photos` is read like any other. The vector must also be one of the table. The complete list of commands is `hack/changesafety/testdata/commands.golden`.
- **Where the programs are.** `cephadm shell` and the Rook toolbox have both. On a plain node `rbd` comes with `ceph-common`, but `radosgw-admin` is in the package of the gateway (`radosgw`), which a Proxmox VE node usually lacks: the S3 pages then say "program missing".
- **Load.** One pace for both programs on a connection (`cephcmd.Pace`): **at most 30 commands a minute of `rbd` and `radosgw-admin` together, one at a time**, and a list and the details of its rows leave 6 of each minute to an object that a person or an agent opened, whose commands go before theirs. One call of a list runs at most 20 commands and waits at most 20 s; what it did not read is `pending`, and the page asks again every 4 s while it makes progress. The health reads keep the other places (a batch or a tool command never takes the place of `status`), and a hanging `rbd` never takes their place; each has its own time limit (30–60 s); an opened image or bucket waits for a running command only until the end of its own round (20 s) and is then told to ask again ; each waits at most 15 s for the monitors and 25–55 s for one OSD operation. `rbd ls` gives the names of a pool at once; the headers (`rbd info`) are read for the visible page only. `rbd status`, `rbd snap ls` and `rbd children` run for an opened image only; `rbd du` only for an image with a valid fast-diff (otherwise it reads every object; the page says "not measured" and why).

> **Warning (Ceph 20):** The plugin runs only read commands, but Ceph's own tool needs write permission on one object to start. Somebody who has this key can damage the gateway's change log. Every start of `radosgw-admin` 20.2 watches the record of the data log's generations (`data_loggenerations_metadata` in the zone's log pool), fails without it, and Ceph counts a watch as a write. On Ceph 20 the S3 user therefore has `allow rw` on the objects whose name begins with `data_loggenerations_metadata` in the default namespace of the zone's log pool (`namespace="" object_prefix …`); cephx has no right on one object alone. Whoever holds its keyring can create and write any object with that prefix there, of any size, and overwrite or delete the record itself: the gateway's data log, which **multisite sync** replicates buckets with, then breaks until an administrator repairs it, and other zones stop receiving changes. A single-site gateway keeps serving S3, but its data log, which bucket sync and some tools read, is damaged as well.
>
> **Ceph 19** needs no write right: its `radosgw-admin` tries the same watch, logs the refusal and reads on. **Ceph 18** is not supported for the S3 part: every start of its `radosgw-admin` re-creates the notify objects of the gateway's control pool, a write that changes their version whatever the options say, so the plugin does not run it and the page says so. A release the plugin was not measured on (newer than 20) gets no command either, nor does a cluster in the middle of an upgrade (daemons of two releases): its S3 part waits for the end of the upgrade. Before any read of the gateway the plugin runs `radosgw-admin --version`, which prints the release of the program on the node before it loads a key or asks a monitor (measured on 20.2): a program of another release than the cluster runs nothing, and the page says which is which.
>
> How it was proven, on 19.2.9 and 20.2.5 with the vectors and rights of the plugin: every object of every gateway pool (size, data, extended attributes, omap, version) was compared before and after a full read round, with the gateway running and stopped. Nothing was created, trimmed or rewritten; on Ceph 20 only the modification time of the watched record changes, because Ceph stores the watch with the object while the process runs. The other writes of the tool's start are turned off in each command instead of permitted: `--rgw_cache_enabled false` (no notify objects in the control pool) and, on Ceph 20, `--rgw_restore_max_objs 0` (no restore queue in the log pool).
>
> One case remains: in a zone where no gateway has ever started, the record does not exist yet. With the rights below the read fails ("denied") and creates nothing. A user given **more** rights than these (a write and class right on the log pool) lets `radosgw-admin` create the record, as a gateway's first start would; the plugin cannot see a user's rights without another command, so give the S3 user exactly the rights below.
>
> **Warning:** The commands below make keys; keep each keyring file readable only by the SSH account.

```sh
# rbd: the pools that hold images. With the profile on some pools only, `rbd children` is refused, so the page of an
# image with a snapshot shows no clones ("denied"). To see them, use `osd 'profile rbd-read-only'` without a pool: it
# also lets the key read the images and objects of every other pool (rgw, cephfs …), read-only.
(umask 077; ceph auth get-or-create client.omniview-rbd mon 'allow service mon r, allow service osd r, allow service pg r' osd 'profile rbd-read-only pool=rbd, profile rbd-read-only pool=vms' -o /etc/ceph/ceph.client.omniview-rbd.keyring)
# radosgw-admin, buckets only (recommended), for the zone "default", Ceph 19
(umask 077; ceph auth get-or-create client.omniview-rgw mon 'allow service mon r, allow service osd r' osd 'allow r class-read pool=.rgw.root, allow r class-read pool=default.rgw.meta namespace=root, allow r class-read pool=default.rgw.buckets.index, allow r class-read pool=default.rgw.log' -o /etc/ceph/ceph.client.omniview-rgw.keyring)
# the same on Ceph 20: one more right, the watch of the warning above
(umask 077; ceph auth get-or-create client.omniview-rgw mon 'allow service mon r, allow service osd r' osd 'allow r class-read pool=.rgw.root, allow r class-read pool=default.rgw.meta namespace=root, allow r class-read pool=default.rgw.buckets.index, allow r class-read pool=default.rgw.log, allow rw pool=default.rgw.log namespace="" object_prefix data_loggenerations_metadata' -o /etc/ceph/ceph.client.omniview-rgw.keyring)
```

On Proxmox VE, `/etc/pve/ceph.conf` names the keyring of every client under `/etc/pve/priv`: put each keyring there (`/etc/pve/priv/ceph.client.omniview-rbd.keyring`, `…-rgw.keyring`), or add a `[client.omniview-rbd]` section with `keyring = /etc/ceph/$cluster.$name.keyring`, as for the read user. Without it the part says "denied" (the key is not found).

`rbd children` looks for clones in every pool of the cluster: with the profile on some pools only, the clones of an image that has a snapshot are "denied" (measured on 18.2, 19.2 and 20.2); `osd 'profile rbd-read-only'` without a pool shows them. The mon rights are `profile rbd` without its `osd blocklist`; never `allow r`, which also reads `config-key`. No manager right is needed.

**S3 keys.** `radosgw-admin` reads the gateway's pools directly, so its rights are rights on RADOS objects, and the user records with every S3 access and secret key lie in the meta pool, namespace `users.uid`. The recommended user above cannot read that namespace: the buckets are shown, the **S3 users page is off** (`user list`, `user stats` and `bucket limit check`, which lists the users, need it; the fill of a bucket's index shards is computed by the plugin from its stats, so the buckets need no users right). To show the users (their ids, number of buckets and use), add `, allow r class-read pool=default.rgw.meta namespace=users.uid` — then **whoever holds that keyring can read every S3 key** with `rados`, even though the plugin never prints one. `.rgw.root` holds the zone's `system_key` in a multisite setup, which the user can read too. The choices:

| | Buckets | Users | Who can read S3 keys |
| --- | --- | --- | --- |
| buckets only (recommended) | yes | off | nobody new on a single site; with multisite, the zone's system key in `.rgw.root` |
| with `users.uid` | yes | ids, buckets, use | the holder of the keyring |
| Admin Ops API (`users=read;buckets=read`) | yes | also display name, suspended, quota | the holder of the API key — not built: the plugin stores no S3 or admin key |

What a user page cannot show without `user info` (which prints the keys): the display name, whether the user is suspended, its quota and its maximum of buckets.

- **The pool page reads nothing of `rbd`.** It shows the totals of the images of a pool only when a page of the explorer in this window read them, and otherwise a link "Block images of this pool".
- **Gone objects.** An image or a bucket that its own page finds deleted, or that a newer list no longer names, leaves the records of its kind and the lists.

### Block images: what they show

The read actions are `storage_images {pool?, namespace?, search?, cursor?}` and `storage_image {pool, namespace?, image}`. The list gives, per image, the size, the snapshots, the features and what the name looks like (a Proxmox VE disk or template disk of a guest, or a Kubernetes volume of the Ceph CSI driver: a guess from the name only, said so), and per pool the number of images and namespaces, the provisioned bytes counted so far ("at least" while headers are missing), the trash and the mirroring mode. An opened image adds its snapshots, its parent and clones, the clients that have it open (their addresses only with `sensitive: true`) and its used bytes when fast-diff is valid; each of these parts has its own state, and a refused or unread part says why instead of "none". A part is off, denied, missing a program, unsupported, failed, partial (with the pools or names left out) or none (no pool with the application rbd), each with its own words. An image that is gone answers `NOT_FOUND`.

### S3 buckets and users: what they show

The read actions are `storage_buckets {search?, cursor?}`, `storage_bucket {tenant?, bucket}` and `storage_s3_users {}` (the same for agents). Each answer carries the state of its part, and a part is one of five things that are never mixed up: **off** (no `rgw_user` in the cluster file), **denied** (cephx refused; for users the answer names the extra right), **program missing** (no `radosgw-admin` on the node or in the toolbox), **no gateway** (no pool of a gateway: no command is run, because `radosgw-admin` on a cluster without one tries to create the default zone), and **empty** (the gateway answered and has no buckets). A failure is told with its reason, never with what `radosgw-admin` printed.

- **Per bucket:** owner (`tenant$user`, or an account id), size and objects (the objects of the `rgw.main` category), quota (a limit of -1 is none; "how full" is the larger of the two shares and only for an enabled quota), versioning (off, enabled, suspended), object lock, creation time, placement, zone group, index shards and their fill, and whether a reshard is queued, in progress or needed. The fill is computed with the defaults of `radosgw-admin bucket limit check` (102,400 objects a shard, a warning from 90 %): a cluster that changed `rgw_safe_max_objects_per_shard` is judged by the defaults. A bucket without an index (indexless, or in another zone group) has no size, and says so.
- **Public** is "acl" only when the bucket ACL grants all users read, write or the right to rewrite the ACL (WRITE_ACP, with which anyone can grant itself access), and "policy" only when the bucket policy has an Allow for every principal without a condition and no Deny statement. "authenticated" says that only the authenticated users of the gateway have a grant. "no" needs the ACL and the bucket policy both read and neither showing a way in. Anything else, such as a policy that cannot be read, a condition, or a public access block that ignores public ACLs, is "unknown", with the reason in the answer of `storage_bucket`. A bucket is never called private because something could not be read. "Not by the bucket" is said of the bucket only (a grant to read the ACL itself, READ_ACP, is named on its page but opens nothing): the ACLs of single objects are not read, so an object can be public in such a bucket.
- **Users:** id, tenant, number of buckets (from `bucket limit check`, which skips a bucket without an index) and stored use (`user stats`, as the gateway recorded it at `last_sync`; the plugin never syncs). Only with the users right. The page of a user shows the buckets that `bucket limit check` names together with those whose stats name the user (so a bucket without an index is found too); its count is "at least" while the bucket list or an owner in it is not read yet, and a search by owner says how many owners are not known yet instead of "none". A user that `bucket limit check` does not print has "Not known" buckets. A page that waits for rows asks again every 4 s; it stops after three asks without progress or 150 asks for one question, says so, and "Read again" starts over.
- **Tenants:** a bucket of a tenant is asked for as `--bucket tenant/bucket`: `radosgw-admin` refuses `--tenant` without a user.
- **Load:** the pace of the connection above (30 commands a minute together with `rbd`, an opened bucket first); every list and answer is kept for 60 seconds (a failure for 15); at most 2,000 buckets and 2,000 users are listed, the first by name, and the answer says when there are more. The list of names costs one command (and one for the reshard queue); the stats of a bucket cost three (`bucket stats`, `policy`, `metadata get bucket.instance`), so a page fills in four buckets at a time: `pending` counts those not read yet, and the page asks again. An answer older than 60 seconds is still shown while the page is read again. `reshard list` stops at 1,000 entries.

## Shelves and slots

Ceph does not know which disks share a shelf. With `broker: {enabled: true}` in the `ssh` section of a cluster (off by default), the plugin starts the systems broker on each host that carries OSDs and that it reaches over SSH, on the connection it already has, and reads `host.drive-topology` with the drive topology grant alone: the broker reads the kernel's files and sends no command to a drive or an enclosure. A host's drives are read when a view needs them and at most every five minutes, or again when a person asks. A broker that no view used for five minutes stops. A start that failed is tried again after 5 s, 15 s, 1 min and then every 5 min; a refused login or key, a failed upload or a host that cannot run the broker waits for the person's Try again.

A person pulls a disk because of these views, so a slot is never guessed; "not known, because …" is the answer whenever the rule below does not hold.

- **One rule gives a drive its slot**, on the slot and on the OSD alike: the slot is occupied by exactly this drive; every host that reports the slot or names the drive in a slot agrees (no host names another drive, reports it empty, finds conflicting evidence, or reports a drive there that it does not present while it presents this one); and the drive is in one bay. A drive named in two slots of one numbering, or in two shelves, has no slot, and neither have those slots. Hosts may number one shelf in two ways (the enclosure's numbers and the host bus adapter's). The two numberings are proven to pair up only when at least two drives named in both give the same difference of numbers and no drive gives another; the slots of one bay in both numberings are then merged before the hosts are compared, so a host that names another drive in the bay or calls it empty in its own numbering makes the bay not known, and each slot lists the others in `same`. Without that proof no slot of the shelf is known: an empty slot in one numbering may be a filled one in the other, and one drive may have moved between the reads of two hosts.
- **What was not read is never free.** A drive shows "no OSD" only when every OSD whose devices are not all known is proven to be elsewhere by Ceph's device id: the id names another drive that a host presents, or it does not contain this drive's serial number while an id has confirmed a drive of the same vendor and model on this cluster. An OSD of a host that was not read, or one without device ids, otherwise makes the use "not known", is listed as maybe lost with each shelf it may be in (a shelf is ruled out only when every slot of it is known and its hosts list every slot), and the shelf says which host was not read.
- **Device ids.** Ceph writes `VENDOR_MODEL_SERIAL` with spaces as `_`, ATA disks often without the vendor, virtio disks as the serial alone. An id confirms a drive in these forms, or when it ends with `_` and the drive's whole serial number of at least 6 characters (vendor and model written otherwise, as on SAS disks of a storage vendor); a serial `1` does not confirm `…_SN_1`. An id that does not contain the serial number at all names another drive.
- **Answers.** The overview has no slots and lists at most 200 OSDs not placed and 200 disks to look at; each shelf is its own answer. The overview and the view of a shelf read every host that carries OSDs, because a slot needs the agreement of all of them; the view of an OSD reads fewer (see Load). A drive is named once in an answer and referred to by `ref`, and the OSDs that may be in every shelf and behind every host are listed once, in `anywhere`, instead of in each shelf's `unplaced` and each host's `behind_unplaced`. This keeps a cluster of 2,000 OSDs in 84 shelves of 24 bays under the 512 KiB of an answer, also with half of its hosts not read and half of its OSDs without device ids; a larger cluster in that state can exceed it, and the answer then says so.
> **Warning:** `ceph pg repair`, which the `repair` read action lists, overwrites the copies that Ceph judges bad; read `docs/checks/data-damaged.md` before you run it.

- **What a pull does to the data.** Each entry of the disks to look at, each slot with a drive or one whose drive no host presents (in the view of a shelf or an OSD), and the OSD of the view of an OSD say what pulling that drive does: the loss of every OSD on it (data, DB and WAL) at once, from the acting set and state of each placement group as the cluster reports them, with the copies counted by hand. For a placement group that is not clean, Ceph's own account of where each object is decides (`pg ls`, read only while such PGs exist: the members that miss no object and the members that hold each object): objects that only the drive holds are a last copy, also on an OSD that is in neither the up nor the acting set (after an upmap, a CRUSH weight of 0 or `out`), objects Ceph cannot find are `maybe_last`, and the members that miss no object count against `min_size`; when nothing is lost, unfound or different and those members keep `min_size`, a placement group that only moves (a rebalance: misplaced, not degraded or undersized) leaves the drive `in_use`, with words that data is moving. Without that account (the key may not run `pg ls`, the answer is too large, or it is older than the PG list and says otherwise), such a placement group gives `maybe_last` when it keeps k copies or chunks or fewer, else `unknown`, never a good word. `last_copy`: placement groups keep too few copies (none for replicas) or chunks (fewer than k for erasure coding, counted by position) to read their data, do not pull; `maybe_last`: it may hold the only copy: placement groups with a copy on it are not active, have unfound objects or have no current state (stale, unknown), a scrub found copies that differ (`repair` lists up to 10 `ceph pg repair` commands: the copy on this drive may be the good one, repair first), or they are still recovering and keep exactly the copies or chunks they need without it; or placement groups of the cluster are not active while an OSD on the drive is down, or while other OSDs may be on it ("data may be lost: N placement groups are down and may need osd.X", the same rule as the simulator's `down_may_need`); `stops_io`: placement groups keep their data but fall below `min_size`, so their I/O stops, do not pull now (with a lost copy, `stops_io` counts these too); `missing`: copies are missing, recovery is not done, or data still moves, wait for recovery; `in_use`: the placement groups on it are clean and keep another copy and `min_size`; `elsewhere`: no placement group has a copy on it and every one is clean (only with current data and a verified placement); `unknown`, with the reason (also for a state token that Ceph does not list, and while a placement group of the cluster has no current state). `partial` marks every verdict for which the OSDs on the drive are not all known. Every verdict holds for that drive alone: two drives that are each `in_use` can together lose data; the simulator answers for several drives at once. Data that is not current never gives `in_use` or `elsewhere`, and a last copy seen in it is `maybe_last`. A verdict that only an OSD not known to be on the drive gives names it in `assumed`. The views offer `ceph osd safe-to-destroy` for the OSDs as a last check to copy; the plugin runs nothing.
- **The disks to look at**, in this order: entries whose pull loses or may lose the last copy, then those that stop I/O (unless only `assumed`); an OSD that runs, is not placed and holds the last copy; a DB or WAL drive whose OSDs are all down (one entry, and the data drives of those OSDs point to it; with one OSD, either of its drives may have failed and both entries say so, and a DB or WAL device that no host presents any more is named in the entry of the data drive); the data drive of each OSD that is down; each slot whose drive no host presents; the data drive of each OSD that is out.
- **Load.** An answer waits at most 20 s for the reads of the hosts; a host still read then is `reading`, counts as not read, and its read goes on for the next view. At most 4 hosts of a cluster are read at once (the broker starts at most 3 at once, and runs at most 8). The view of an OSD reads its host first, then the hosts that reached one of its shelves at their last read and those never read; a host whose last read reached none of its shelves cannot contradict one of its slots.
- **Serial numbers and WWNs** are asset data: they are in the answers, which agents can read, only with `sensitive: true` in the cluster file. Without it drives have no serial number or WWN, texts name a drive by its model and the host's device, shelves and slots have ids derived from the enclosure id (`shelf-` and 16 hex digits) and the shelf name ends with those, and the answer says `sensitive: false`. The action cannot tell a person from an agent, so the setting holds for both.
- An OSD is joined to a drive only through the devices that `osd metadata` names (`bluestore_bdev_devices`, the DB and WAL devices), followed through partitions, LVM, dm-crypt and multipath, and only when Ceph's device id or by-path name agrees with the drive that the host presents under that name now. Otherwise the OSD is not placed, with the reason; nothing is guessed.
- Hosts that share a shelf report the same enclosure id and the same WWNs: the shelf is one shelf, reached by both. Losing it loses the OSDs of both hosts. The disks behind a host are every drive it reaches; losing them loses the OSDs of every host that uses them.
- A slot number is the number of the enclosure or of the host bus adapter, which need not be the label printed on the shelf. A slot that no host can tell is not known, never empty.
- When CRUSH has buckets of type `shelf`, `enclosure`, `jbod` or `jbof`, each is matched to the physical shelf that holds the data of more than half of all its OSDs, placed or not; the OSDs whose disk is in another shelf are a next action on the Shelves page, one for each bucket and shelf, with the counts ("7 of 12; 3 are in other shelves, 2 have no known shelf").
- Without the broker everything else works as before, and the views say how to turn it on. `make broker` embeds the linux/amd64 broker of the version `go.mod` pins (`hack/package.sh` runs it); a build without it says "not bundled".

## Development

```sh
# the shared SSH packages (github.com/omniviewdev/systems-broker) are in a private repository
export GOWORK=off GOPRIVATE='github.com/omniviewdev/*'
go build ./... && go vet ./... && go test ./...
cd ui && pnpm install && pnpm typecheck && pnpm lint && pnpm test && pnpm build
hack/package.sh 0.0.0 linux_amd64        # builds, packs and verifies dist/ceph-linux_amd64.tar.gz
```

`pkg/placement` computes CRUSH placement offline; `pkg/cephcmd`, `pkg/cluster` and `pkg/analysis` read and analyse a cluster; `pkg/connections` and `pkg/plugin` are the plugin; `pkg/sshrunner` runs `ceph` over SSH and in the toolbox of a Rook cluster (`sshrunner/sshdtest` is the in-process SSH server and Kubernetes API server of the tests). `hack/sandbox` runs the transport, every command of the table and the analyses against a real cluster (see its header; `SANDBOX_TRANSPORT=rook` for a toolbox, see `hack/sandbox/rook.go`).

## Releases

Every release needs release notes in `docs/releases/<version>.md`, committed before tagging. The publish workflow fails before the build if the file is missing or has only headings. The plugin is built on plugin-sdk v0.86.0, the SDK of Omniview 0.37.0, which holds the `ceph.*` link kinds; an older host is not sent them. `ov plugin verify` checks the archive against the contract index of the host (`--host-sdk` for its SDK).
