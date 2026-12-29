package plugin

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"
	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/omniviewdev/systems-broker/pkg/client"
	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/broker"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

// The shelf views. With ssh.broker.enabled, the plugin runs the systems broker on each host that carries OSDs and has
// SSH, with the drive topology grant alone: it reads sysfs and sends no command to a drive or an enclosure. A host's
// drives are read when a view needs them, at most every drivesTTL unless the person refreshes.
const (
	actionShelves      = "shelves"
	actionShelvesRetry = "shelves-retry"

	// drivesTTL is how long a host's drives are reused before a view reads them again.
	drivesTTL = 5 * time.Minute
	// shelvesTimeout bounds one read of a host, which goes on after the answer: starting a broker uploads it first,
	// which takes up to two minutes on a slow link.
	shelvesTimeout = 3 * time.Minute
	// shelvesWait is the longest an answer waits for the read of a host, counted from the start of the read: a host
	// still read then is "reading", and the next view uses its read.
	shelvesWait = 20 * time.Second
	// maxDriveReads is the most hosts of a cluster read at once: below the brokers' limit of open brokers, so that a
	// large cluster is read in turns instead of refused (nodebroker.MaxStarts bounds the starts among them to 3).
	maxDriveReads = 4
	// judgeTimeout bounds what the pulls of one answer compute.
	judgeTimeout = 10 * time.Second
	// drivesReadTimeout bounds one read of a running broker.
	drivesReadTimeout = 30 * time.Second
)

// Broker states of a cluster as the shelf views see it.
const (
	brokerOn         = "on"
	brokerOff        = "off"
	brokerNoSSH      = "no_ssh"
	brokerNotBundled = "not_bundled"
)

// brokerTexts are the plugin's words in the brokers' failures.
func brokerTexts(spec connections.Spec) nodebroker.Texts {
	return nodebroker.Texts{
		Enable:    "Set broker: {enabled: true} in the ssh section of the cluster in " + spec.File + "; the connection then starts again.",
		Install:   "Install a release of the plugin, or build it with make broker.",
		Closed:    "The connection to this cluster was stopped.",
		Reconnect: "Connect to the cluster again.",
	}
}

// newBrokers builds the brokers of a connection that reaches its hosts over SSH. They get the drive topology grant and
// nothing else.
func newBrokers(spec connections.Spec, acc *sshrunner.Access) *nodebroker.Brokers {
	if acc == nil {
		return nil
	}
	log := logging.Default().Named("ceph.broker").With(logging.String("cluster_id", spec.ID))
	return nodebroker.New(&nodebroker.Config{
		SSH: acc.Manager, Section: spec.SSH, Source: broker.Source, Log: sshrunner.Slog(log),
		Owner: "omniview-ceph", Cluster: spec.ID, Texts: brokerTexts(spec),
		Grants: nodebroker.Grants{DriveTopology: true},
	})
}

// drives keeps the drive topology of each host for drivesTTL. One read of a host runs at a time; a caller that comes
// while it runs shares it.
type drives struct {
	mu    sync.Mutex
	hosts map[string]*drivesRead
	// shelves are the enclosures each host reached at its last read, kept beyond drivesTTL: they tell which hosts an
	// OSD view needs.
	shelves map[string][]string
	// reads bounds the reads that run at once; wait is shelvesWait unless a test sets it.
	reads chan struct{}
	wait  time.Duration
}

type drivesRead struct {
	done    chan struct{}
	started time.Time
	topo    shelves.Topology
}

// shelvesOutput is one view of the shelves (see shelves.Report): an overview without slots, one shelf, or one OSD.
type shelvesOutput struct {
	Data cluster.Freshness `json:"data"`
	FSID string            `json:"fsid"`
	Seq  uint64            `json:"seq"`
	// Broker is "on", or why the shelves are not read: "off" (ssh.broker.enabled is not set), "not_bundled" or
	// "no_ssh"; Reason and Fix say it in words.
	Broker string `json:"broker"`
	Reason string `json:"reason,omitempty"`
	Fix    string `json:"fix,omitempty"`
	// View is "overview", "shelf" or "osd".
	View string `json:"view"`
	// Sensitive: serial numbers, WWNs and enclosure identifiers are in the answer (sensitive: true in the cluster
	// file); without it they were held back.
	Sensitive bool              `json:"sensitive"`
	Hosts     []shelves.Host    `json:"hosts"`
	Shelves   []shelves.Shelf   `json:"shelves"`
	Drives    []shelves.Drive   `json:"drives"`
	OSDs      []shelves.OSD     `json:"osds"`
	Anywhere  []int32           `json:"anywhere"`
	MoreOSDs  int               `json:"more_osds,omitempty"`
	Look      []shelves.Look    `json:"look"`
	MoreLook  int               `json:"more_look,omitempty"`
	Crush     []shelves.Bucket  `json:"crush"`
	Actions   []analysis.Action `json:"actions"`
	Placed    int               `json:"placed"`
	Unplaced  int               `json:"unplaced"`
}

func shelvesDescriptors() []sdkaction.Descriptor {
	return []sdkaction.Descriptor{
		descriptor(actionShelves, "Shelves and slots", "server",
			"Shows the shelf and slot of each OSD's drives. Without osd or shelf it gives an overview: the hosts, the shelves without their slots, the OSDs whose devices are not all known, the OSDs that are down or out with the slot of their data drive, and the OSDs that CRUSH puts in another shelf than the one their disk is in. With shelf it gives that shelf's slots, drives and OSDs; with osd the slots of that OSD's data, DB and WAL. A slot is named only when every host agrees and the drive is in one bay; otherwise the answer says why it is not known. controller lists, without a slot, the drives behind the RAID controller of a slotless enclosure that is the only one its host reports there. Serial numbers and WWNs are in the answer only with sensitive: true in the cluster file. It needs ssh.broker.enabled for the cluster; without it the answer says how to turn it on. The broker reads only the kernel's files and sends no command to a drive or an enclosure.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"osd":   {Type: sdkaction.SchemaInteger, Description: "Only this OSD, such as 3 for osd.3: its devices and slots, without the other slots.", Minimum: sdkaction.Number("0")},
					"shelf": {Type: sdkaction.SchemaString, Description: "Only this shelf, by the id the overview gives it: its slots, drives and OSDs.", MinLength: new(uint64(1))},
					"since": {Type: sdkaction.SchemaInteger, Description: "Use no read of the drives older than this time, in milliseconds since 1970. Without it a read of the last five minutes is used.", Minimum: sdkaction.Number("0")},
				},
				AdditionalProperties: new(false),
			}, reflect.TypeFor[shelvesOutput]()),
		{
			ID: actionShelvesRetry, Label: "Start the broker again", Icon: "rotate-ccw", Hidden: true,
			Description: "Lets the broker of a host start again at once after a failed start. For the person who reads the shelf views.",
			Scope:       sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Presentation: notForAgents(),
			ParamsSchema: &sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"host": {Type: sdkaction.SchemaString, Description: "The host, as the shelf view names it.", MinLength: new(uint64(1))},
					"at":   {Type: sdkaction.SchemaInteger, Description: "The time of the person's press, in milliseconds since 1970: each press is one request."},
				},
				Required:             []string{"host"},
				AdditionalProperties: new(false),
			},
			OutputSchema: actionSchemaOf(reflect.TypeFor[retryOutput]()),
		},
	}
}

type retryOutput struct {
	Host string `json:"host"`
}

func (s *session) runShelvesAction(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	if req.Action == actionShelvesRetry {
		params, err := parameters(req.Input, "host", "at")
		if err != nil {
			return resource.Value{}, err
		}
		host, err := textParam(params, "host", true, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		if s.brokers != nil {
			s.brokers.Retry(host)
		}
		s.drives.forget(host)
		return answer(retryOutput{Host: host})
	}
	params, err := parameters(req.Input, "osd", "shelf", "since")
	if err != nil {
		return resource.Value{}, err
	}
	osd := int32(-1)
	if _, ok := params["osd"]; ok {
		if osd, err = intParam(params, "osd"); err != nil {
			return resource.Value{}, err
		}
	}
	shelf, err := textParam(params, "shelf", false, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	if osd >= 0 && shelf != "" {
		return resource.Value{}, invalidInput("shelf", "Give osd or shelf, not both.")
	}
	var since time.Time
	if v, ok := params["since"]; ok {
		var ms int64
		switch x := v.(type) {
		case int64:
			ms = x
		case uint64:
			ms = int64(min(x, 1<<62))
		case float64:
			ms = int64(x)
		}
		if ms <= 0 {
			return resource.Value{}, invalidInput("since", "since must be a time in milliseconds since 1970.")
		}
		since = time.UnixMilli(ms)
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	in := shelves.InputOf(snap)
	out := shelvesOutput{Data: snap.Freshness(cluster.PartOSDMap, cluster.PartPGs, cluster.PartPGDetails, cluster.PartUsage, cluster.PartMetadata), FSID: snap.FSID, Seq: snap.Seq}
	out.Broker, out.Reason, out.Fix = s.brokerState()
	// The hosts and the placement check of the snapshot (for what a pull does) are read together, at most shelvesWait.
	waitCtx, cancel := context.WithTimeout(ctx, shelvesWait)
	defer cancel()
	checked := make(chan *analysis.PlacementCheck, 1)
	go func() {
		checkSnap, check, err := s.placementCheck(waitCtx)
		if err != nil || checkSnap.Seq != snap.Seq {
			check = nil
		}
		checked <- check
	}()
	topologies := s.hostsFor(waitCtx, in, osd, out.Broker, since)
	var check *analysis.PlacementCheck
	select {
	case check = <-checked:
	case <-waitCtx.Done():
	}
	judgeCtx, cancelJudge := context.WithTimeout(ctx, judgeTimeout)
	defer cancelJudge()
	judge := analysis.NewPullJudge(snap, check)
	judge.LastCheck(s.placements.Verified(snap))
	opts := shelves.Options{Sensitive: s.spec.Sensitive, Pull: func(known []int32, complete bool) analysis.Pull {
		return judge.Judge(judgeCtx, known, complete)
	}}
	rep := shelves.Build(in, topologies, opts)
	view := rep.Overview()
	var ok bool
	switch {
	case osd >= 0:
		if view, ok = rep.OSDView(osd); !ok {
			return resource.Value{}, noSuchOSD(snap)
		}
	case shelf != "":
		if view, ok = rep.ShelfView(shelf); !ok {
			return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "No host reports a shelf with that id now."}
		}
	}
	out.View, out.Sensitive = view.View, view.Sensitive
	out.Hosts, out.Shelves, out.Drives, out.OSDs, out.MoreOSDs = view.Hosts, view.Shelves, view.Drives, view.OSDs, view.MoreOSDs
	out.Anywhere = view.Anywhere
	out.Look, out.MoreLook, out.Crush, out.Actions = view.Look, view.MoreLook, view.Crush, view.Actions
	out.Placed, out.Unplaced = view.Placed, view.Unplaced
	return answer(out)
}

// brokerState says whether the shelf views can read the hosts, and if not why and what to do.
func (s *session) brokerState() (state, reason, fix string) {
	switch {
	case s.brokers == nil:
		return brokerNoSSH, "This cluster is reached through the Kubernetes API, not over SSH, so the plugin cannot read the drives of its hosts.", ""
	case s.spec.SSH == nil || !s.spec.SSH.Broker.Enabled:
		return brokerOff, "The shelf views read the drives of each host with the systems broker, which this cluster does not let the plugin run.",
			brokerTexts(s.spec).Enable + " The broker reads only the kernel's files, with the drive topology grant alone, and sends no command to a drive or an enclosure."
	case broker.Source.Bundled() != nil:
		return brokerNotBundled, "This build of the plugin does not contain the broker.", brokerTexts(s.spec).Install
	default:
		return brokerOn, "", ""
	}
}

// hostsFor reads the hosts a view needs. A slot is named only when every host that reports it agrees, so the
// overview and the view of a shelf read every host that carries OSDs. The view of an OSD reads its host first, then
// the hosts that may share one of its shelves (drives.peers): a host whose last read reached none of them cannot
// contradict a slot of them.
func (s *session) hostsFor(ctx context.Context, in shelves.Input, osd int32, state string, since time.Time) map[string]shelves.Topology {
	all := shelves.HostsOf(in)
	own := ""
	for i := range in.Metadata {
		if in.Metadata[i].ID == osd {
			own = shelves.PhysicalHost(in.Metadata[i].Hostname)
		}
	}
	if osd < 0 || own == "" {
		return s.topologies(ctx, all, state, since)
	}
	out := s.topologies(ctx, []string{own}, state, since)
	maps.Copy(out, s.topologies(ctx, s.drives.peers(own, all), state, since))
	return out
}

// topologies reads the drives of hosts, in parallel.
func (s *session) topologies(ctx context.Context, hosts []string, state string, since time.Time) map[string]shelves.Topology {
	out := make(map[string]shelves.Topology, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, host := range hosts {
		if host == "" {
			continue
		}
		wg.Go(func() {
			t := s.topology(ctx, host, state, since)
			mu.Lock()
			out[host] = t
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// topology is the drive topology of one host, or why there is none.
func (s *session) topology(ctx context.Context, host, state string, since time.Time) shelves.Topology {
	switch state {
	case brokerOn:
	case brokerOff:
		return shelves.Topology{State: brokerOff, Reason: "The broker is not enabled for this cluster.", Fix: brokerTexts(s.spec).Enable}
	case brokerNotBundled:
		return shelves.Topology{State: brokerNotBundled, Reason: "This build of the plugin does not contain the broker.", Fix: brokerTexts(s.spec).Install}
	default:
		return shelves.Topology{State: brokerNoSSH, Reason: "The plugin has no SSH to " + host + "."}
	}
	if !slices.Contains(s.acc.NodeNames(), host) {
		return shelves.Topology{State: brokerNoSSH,
			Reason: host + " carries OSDs, but it is not one of the hosts of the cluster in " + s.spec.File + ", so the plugin has no SSH to it.",
			Fix:    "Add " + host + " to the hosts of the cluster, or to ssh.nodes with its address, in " + s.spec.File + "."}
	}
	return s.drives.read(ctx, host, since, func() shelves.Topology {
		// The read outlives a caller that leaves, for the others that wait for it; it ends with the session.
		ctx, cancel := context.WithTimeout(s.life, shelvesTimeout)
		defer cancel()
		return s.readDrives(ctx, host)
	})
}

// readDrives runs host.drive-topology on the broker of host.
func (s *session) readDrives(ctx context.Context, host string) shelves.Topology {
	lease, err := s.brokers.Acquire(ctx, host)
	if err != nil {
		return s.brokerFailure(host, err)
	}
	defer lease.Release()
	readCtx, cancel := context.WithTimeout(ctx, drivesReadTimeout)
	defer cancel()
	topo, err := lease.Client().DriveTopology(readCtx)
	if err != nil {
		class := "other"
		reason := "The broker on " + host + " could not read the drives."
		if remote, ok := errors.AsType[*client.Error](err); ok {
			class = remote.Code.String()
			if remote.Code.String() == "UNSUPPORTED" {
				reason = "The broker on " + host + " cannot read drives on this host."
			}
		} else if errors.Is(readCtx.Err(), context.DeadlineExceeded) {
			class, reason = "timeout", "The broker on "+host+" did not finish reading the drives in "+drivesReadTimeout.String()+"."
		}
		cephLog().Warnw(ctx, "drive topology read failed", "node", host, "error_class", class)
		return shelves.Topology{Node: host, State: "failed", Reason: reason}
	}
	return shelves.Topology{Drives: topo, Node: host, ReadAt: time.Now()}
}

// brokerFailure is a host whose broker did not start, with its reason and when it starts again.
func (s *session) brokerFailure(host string, err error) shelves.Topology {
	t := shelves.Topology{Node: host, State: "failed", Reason: "The broker on " + host + " did not start."}
	if failure, ok := errors.AsType[*sshaccess.Error](err); ok {
		t.Reason, t.Fix = failure.Title+": "+failure.Message, failure.Suggestion
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Reason = "The broker on " + host + " did not start in time."
	}
	status := s.brokers.Status(host)
	if status.State != "" {
		t.State = string(status.State)
	}
	t.NeedsRetry = status.NeedsRetry
	if !status.RetryAt.IsZero() {
		at := status.RetryAt
		t.RetryAt = &at
	}
	return t
}

// read returns host's topology: the kept one unless it is older than drivesTTL or than since. Only a read that
// succeeded is kept.
func (d *drives) read(ctx context.Context, host string, since time.Time, read func() shelves.Topology) shelves.Topology {
	d.mu.Lock()
	if d.hosts == nil {
		d.hosts = map[string]*drivesRead{}
	}
	if d.reads == nil {
		d.reads = make(chan struct{}, maxDriveReads)
	}
	wait := cmp.Or(d.wait, shelvesWait)
	r := d.hosts[host]
	if r != nil {
		select {
		case <-r.done:
			if r.topo.Drives == nil || r.topo.ReadAt.Before(since) || time.Since(r.topo.ReadAt) > drivesTTL {
				r = nil
			}
		default:
			// A read runs: share it.
		}
	}
	if r == nil {
		r = &drivesRead{done: make(chan struct{}), started: time.Now()}
		d.hosts[host] = r
		go func() {
			defer close(r.done)
			d.reads <- struct{}{}
			defer func() { <-d.reads }()
			r.topo = read()
			d.remember(host, r.topo)
		}()
	}
	d.mu.Unlock()
	timer := time.NewTimer(time.Until(r.started.Add(wait)))
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
	case <-ctx.Done():
	}
	// A read that has finished wins over a wait that ended at the same time: select picks among ready cases at random.
	select {
	case <-r.done:
		return r.topo
	default:
	}
	return shelves.Topology{Node: host, State: shelves.HostReading,
		Reason: "The drives of " + host + " are still being read; the next view uses the read."}
}

// remember keeps the enclosures that a read reached.
func (d *drives) remember(host string, t shelves.Topology) {
	if t.Drives == nil {
		return
	}
	var ids []string
	for _, r := range t.Drives.Batch.GetRecords() {
		if e := r.GetEnclosure(); e != nil && e.LogicalIdentifier != nil && !strings.Contains(r.GetId(), "@") {
			ids = append(ids, r.GetId())
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.shelves == nil {
		d.shelves = map[string][]string{}
	}
	d.shelves[host] = ids
}

// peers are the hosts of all, besides host, that an OSD view of host reads: those that reached one of its enclosures
// at their last read, and those never read, which may reach one. A host whose last read reached none of them is left
// out: only recabling makes it reach one. All of them, for a host never read.
func (d *drives) peers(host string, all []string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	mine, known := d.shelves[host]
	out := []string{}
	for _, h := range all {
		theirs, read := d.shelves[h]
		if h != host && (!known || !read || slices.ContainsFunc(theirs, func(id string) bool { return slices.Contains(mine, id) })) {
			out = append(out, h)
		}
	}
	return out
}

// forget drops what is kept of host.
func (d *drives) forget(host string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.hosts[host]; r != nil {
		select {
		case <-r.done:
			delete(d.hosts, host)
		default:
		}
	}
}

// noSuchOSD answers for an OSD id that the report does not have: "not found" only once the OSD map was read, so that
// the first seconds of a connection do not deny an OSD that exists.
func noSuchOSD(snap *cluster.Snapshot) error {
	if st := snap.Part(cluster.PartOSDMap); !st.HasData() {
		return unreadError(&analysis.UnreadError{Part: cluster.PartOSDMap, Status: st})
	}
	return &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no OSD with that id."}
}
