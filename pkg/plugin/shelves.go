package plugin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"
	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/omniviewdev/systems-broker/pkg/bootstrap"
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
	// shelvesStall ends the start of a broker that shows no sign of life: no step, no byte arriving, and not waiting for
	// another upload. The read of a host is not cut by its age: an upload at 0.9 Mbit/s takes about 100 s per host, hosts
	// upload one after another, and the library ends one upload at 15 minutes. The library's own limit for a link
	// that stalls is 30 s, and a node that unpacks or starts its broker has the minutes of the library's checks: this is
	// the last word of the plugin, above them.
	shelvesStall = 5 * time.Minute
	// shelvesPoll is how often the status of a starting broker is looked at for a sign of life.
	shelvesPoll = time.Second
	// shelvesWait is the longest an answer waits for the read of a host, counted from the start of the read: a host
	// still read then is "reading", and the next view uses its read.
	shelvesWait = 20 * time.Second
	// shelvesSettle is how long an answer waits for the other hosts once one has been read: a host that is read is
	// shown at once, and one that uploads its broker for minutes does not hold it back.
	shelvesSettle = 2 * time.Second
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
func newBrokers(spec connections.Spec, acc *sshrunner.Access) hostBrokers {
	if acc == nil {
		return nil
	}
	log := logging.Default().Named("ceph.broker").With(logging.String("cluster_id", spec.ID))
	brokers := nodebroker.New(&nodebroker.Config{
		SSH: acc.Manager, Section: spec.SSH, Source: broker.Source, Log: sshrunner.Slog(log),
		Owner: "omniview-ceph", Cluster: spec.ID, Texts: brokerTexts(spec),
		Grants: nodebroker.Grants{DriveTopology: true},
	})
	// Bytes of an upload that arrive at a host prove the connection of the cluster: the runner does not call a late
	// answer lost while they do.
	acc.Uploads.SetSource(func() map[string]int64 {
		uploading := map[string]int64{}
		for _, name := range acc.NodeNames() {
			if st := brokers.Status(name); st.State == nodebroker.Starting && st.Phase == nodebroker.PhaseUploading {
				uploading[name] = st.BytesSent
			}
		}
		return uploading
	})
	return liveBrokers{brokers}
}

// drives keeps the drive topology of each host for drivesTTL. One read of a host runs at a time; a caller that comes
// while it runs shares it.
type drives struct {
	mu    sync.Mutex
	hosts map[string]*drivesRead
	// shelves are the enclosures each host reached at its last read, kept beyond drivesTTL: they tell which hosts an
	// OSD view needs.
	shelves map[string][]string
	// reads bounds the reads that run at once; wait, settle, poll and stall are shelvesWait, shelvesSettle,
	// shelvesPoll and shelvesStall unless a test sets them.
	reads  chan struct{}
	wait   time.Duration
	settle time.Duration
	poll   time.Duration
	stall  time.Duration
	// running holds the way to end the start of each host that is being read, and held what a host answers until the
	// person's Try again: a start that a person stopped, or that showed no sign of life, is not begun again by a view.
	running map[string]context.CancelCauseFunc
	held    map[string]shelves.Topology
	// removing marks the hosts whose kept broker is being removed; slots holds how to give back the read place of a host.
	removing map[string]bool
	slots    map[string]func()
	// uploads is what views saw of each host's upload, for its rate and for the silence of its link.
	uploads map[string]*uploadTrack
}

// uploadTrack is what views saw of one upload: when and at how many bytes the first view saw it, and when the bytes last
// moved.
type uploadTrack struct {
	since, lastAt time.Time
	lastSent      int64
}

// track says how long the upload of host has been seen (by the watcher of the session, every watcherEvery, and by the
// views), its rate (all bytes that arrived over that time, not a short window: the first megabytes go into the buffers of
// the link at once and arrive late), and for how long no byte arrived. All are zero outside the uploading phase.
func (d *drives) track(host string, st *nodebroker.Status) (age time.Duration, rate float64, quiet time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st.State != nodebroker.Starting || st.Phase != nodebroker.PhaseUploading {
		delete(d.uploads, host)
		return 0, 0, 0
	}
	if d.uploads == nil {
		d.uploads = map[string]*uploadTrack{}
	}
	now := time.Now()
	u := d.uploads[host]
	if u == nil {
		u = &uploadTrack{since: now, lastAt: now, lastSent: st.BytesSent}
		d.uploads[host] = u
	}
	if st.BytesSent < u.lastSent {
		// Fewer bytes than before: another upload began.
		*u = uploadTrack{since: now, lastAt: now, lastSent: st.BytesSent}
	}
	if st.BytesSent != u.lastSent {
		u.lastSent, u.lastAt = st.BytesSent, now
	}
	age, quiet = now.Sub(u.since), now.Sub(u.lastAt)
	if age > 0 && st.BytesSent > 0 {
		rate = float64(st.BytesSent) / age.Seconds()
	}
	return age, rate, quiet
}

// watcherEvery is how often the watcher of a session looks at the starts of its brokers while one is under way, whatever
// pages are open: the begin of an upload is seen at most this late. A test shortens it.
var watcherEvery = 500 * time.Millisecond

// ensureWatch starts the watcher when none runs. It begins with a start and ends with it: after two looks at no start
// under way it stops, and the next start begins it again.
func (s *session) ensureWatch() {
	if s.watching.CompareAndSwap(false, true) {
		go s.watchUploads()
	}
}

// watchUploads looks at every host's start every watcherEvery until none is under way, or the session ends, so that the
// age of an upload is counted from its begin and not from the first page that asked.
func (s *session) watchUploads() {
	defer s.watching.Store(false)
	tick := time.NewTicker(watcherEvery)
	defer tick.Stop()
	idle := 0
	for idle < 2 {
		select {
		case <-s.life.Done():
			return
		case <-tick.C:
		}
		busy := false
		for _, host := range s.acc.NodeNames() {
			st := s.brokers.Status(host)
			s.drives.track(host, &st)
			busy = busy || st.State == nodebroker.Starting
		}
		if busy {
			idle = 0
		} else {
			idle++
		}
	}
}

// quietAfter is how long an upload may show no new byte before the page says so.
const quietAfter = 10 * time.Second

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
		if s.brokers == nil {
			return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This connection has no broker on its hosts."}
		}
		params, err := parameters(req.Input, "host", "at")
		if err != nil {
			return resource.Value{}, err
		}
		host, err := textParam(params, "host", true, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		s.brokers.Retry(host)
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

// topologies reads the drives of hosts, in parallel. Once a host has its answer (the drives, or why not) the others
// get shelvesSettle more: a host that is still being read, such as one that uploads its broker, is then shown as
// reading, with how far its upload is, and the next view uses its read.
func (s *session) topologies(ctx context.Context, hosts []string, state string, since time.Time) map[string]shelves.Topology {
	out := make(map[string]shelves.Topology, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	// waits ends the wait of each host that has no answer yet; first is when a host got its answer.
	waits := map[string]context.CancelFunc{}
	var first time.Time
	for _, host := range hosts {
		if host == "" {
			continue
		}
		hostCtx, cancel := context.WithCancel(ctx)
		mu.Lock()
		waits[host] = cancel
		mu.Unlock()
		wg.Go(func() {
			defer cancel()
			t := s.topology(hostCtx, host, state, since)
			mu.Lock()
			out[host] = t
			delete(waits, host)
			if first.IsZero() && t.State != shelves.HostReading {
				first = time.Now()
			}
			mu.Unlock()
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	poll := cmp.Or(s.drives.poll, shelvesPoll)
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return out
		case <-tick.C:
		}
		mu.Lock()
		if !first.IsZero() && time.Since(first) >= cmp.Or(s.drives.settle, shelvesSettle) {
			for host, cancel := range waits {
				if st := s.brokers.Status(host); st.State == nodebroker.Starting && (st.Phase == nodebroker.PhaseUploading || st.Phase == nodebroker.PhaseWaiting) {
					cancel()
				}
			}
		}
		mu.Unlock()
	}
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
	t := s.drives.read(ctx, host, since, func() shelves.Topology {
		if held, ok := s.drives.heldFor(host); ok {
			return held
		}
		// The read outlives a caller that leaves, for the others that wait for it, and the page that left: it ends with
		// the session, when a person stops it, or when the start shows no sign of life. It is not cut by its age.
		ctx, end := context.WithCancelCause(s.life)
		defer end(nil)
		s.drives.begin(host, end)
		defer s.drives.end(host)
		return s.readDrives(ctx, host, end)
	})
	if t.State == shelves.HostReading {
		return s.reading(host, t)
	}
	return t
}

// reading says how far the start of the broker of a host that is still read has come.
func (s *session) reading(host string, t shelves.Topology) shelves.Topology {
	st := s.brokers.Status(host)
	age, rate, quiet := s.drives.track(host, &st)
	if up := uploadOf(&st, age, rate, quiet); up != nil {
		t.Upload, t.Reason = up, uploadWords(up)
		// A link that stands still keeps the last known state, and says for how long nothing came.
		if quiet >= quietAfter {
			t.Reason += fmt.Sprintf("; no answer from the node for %d s", int(quiet.Seconds()))
		}
	}
	return t
}

// readDrives runs host.drive-topology on the broker of host. end ends ctx with a cause.
func (s *session) readDrives(ctx context.Context, host string, end context.CancelCauseFunc) shelves.Topology {
	s.ensureWatch()
	watching := make(chan struct{})
	go s.watchStart(ctx, host, end, watching)
	lease, err := s.brokers.Acquire(ctx, host)
	close(watching)
	if err != nil {
		return s.brokerFailure(ctx, host, err)
	}
	defer lease.Release()
	readCtx, cancel := context.WithTimeout(ctx, drivesReadTimeout)
	defer cancel()
	topo, err := lease.DriveTopology(readCtx)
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

// stalled is the cause of a start that was ended for showing no sign of life.
type stalled struct {
	host  string
	quiet time.Duration
}

func (e *stalled) Error() string {
	return "The broker on " + e.host + " showed no sign of life for " + e.quiet.String() + ": no step, and no byte of the upload arrived."
}

// watchStart ends the start of host's broker, which is not cut by its age, when its status shows no sign of life for
// the stall time: no new step, no byte arriving on the node, and not waiting for the place of another upload. It
// stops when done is closed.
func (s *session) watchStart(ctx context.Context, host string, end context.CancelCauseFunc, done <-chan struct{}) {
	poll, stall := cmp.Or(s.drives.poll, shelvesPoll), cmp.Or(s.drives.stall, shelvesStall)
	tick := time.NewTicker(poll)
	defer tick.Stop()
	type sign struct {
		state nodebroker.State
		phase nodebroker.Phase
		sent  int64
	}
	var last sign
	moved := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-tick.C:
		}
		st := s.brokers.Status(host)
		if st.State == nodebroker.Starting && (st.Phase == nodebroker.PhaseWaiting || st.Phase == nodebroker.PhaseUploading) {
			s.drives.releaseSlot(host)
		}
		seen := sign{st.State, st.Phase, st.BytesSent}
		if seen != last || st.Phase == nodebroker.PhaseWaiting {
			last, moved = seen, time.Now()
		} else if time.Since(moved) >= stall {
			end(&stalled{host: host, quiet: stall})
			return
		}
	}
}

// brokerFailure is a host whose broker did not start, with its reason and when it starts again. ctx is the read's: a
// person's stop and a start without a sign of life end it with their own cause, which is no failure of the broker.
func (s *session) brokerFailure(ctx context.Context, host string, err error) shelves.Topology {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errStopped):
		return s.drives.hold(host, stoppedTopology(host, wordsCanceled))
	case errors.Is(cause, errRemoved):
		return stoppedTopology(host, wordsRemoving)
	}
	// The library ends a start itself when a removal runs: the plugin's own context is alive, and a hold says why.
	if t, ok := s.drives.heldFor(host); ok && s.life.Err() == nil && errors.Is(err, context.Canceled) {
		return t
	}
	if stall, ok := errors.AsType[*stalled](context.Cause(ctx)); ok {
		return s.drives.hold(host, shelves.Topology{Node: host, State: "failed", NeedsRetry: true, Reason: stall.Error(),
			Fix: "Check the link to " + host + ", then try again."})
	}
	t := shelves.Topology{Node: host, State: "failed", Reason: "The broker on " + host + " did not start."}
	if s.life.Err() != nil {
		t.Reason = "The connection to the cluster was stopped before the broker on " + host + " started."
		return t
	}
	if failure, ok := errors.AsType[*sshaccess.Error](err); ok {
		t.Reason, t.Fix = failure.Title+": "+failure.Message, failure.Suggestion
		if exited, ended := errors.AsType[*bootstrap.Failure](err); ended && exited.Kind == bootstrap.FailBrokerExited {
			// The page says the exit status; the broker's last words are in the log and nowhere else.
			t.Fix = "Check that the node can run the broker (its architecture and system). Its last words are in the log."
		}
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
			release := sync.OnceFunc(func() { <-d.reads })
			d.mu.Lock()
			if d.slots == nil {
				d.slots = map[string]func(){}
			}
			d.slots[host] = release
			d.mu.Unlock()
			defer func() {
				release()
				d.mu.Lock()
				delete(d.slots, host)
				d.mu.Unlock()
			}()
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

// begin records the way to end the read of host that has begun; end drops it.
func (d *drives) begin(host string, cancel context.CancelCauseFunc) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running == nil {
		d.running = map[string]context.CancelCauseFunc{}
	}
	d.running[host] = cancel
}

func (d *drives) end(host string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.running, host)
}

// hold keeps t as the answer for host until forget: no view starts the broker of host again before the person says.
func (d *drives) hold(host string, t shelves.Topology) shelves.Topology {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held == nil {
		d.held = map[string]shelves.Topology{}
	}
	d.held[host] = t
	return t
}

func (d *drives) heldFor(host string) (shelves.Topology, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.held[host]
	return t, ok
}

// The words of a host that a person keeps stopped.
// settled: a check that got an answer says what the node keeps, which a removal of unknown outcome could not.
func (d *drives) settled(host string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.held[host]; ok && t.State == shelves.HostStopped && t.Reason == wordsRemovalUnknown {
		d.held[host] = stoppedTopology(host, wordsStoppedAfter)
	}
}

const (
	wordsCanceled = "You canceled its start. Nothing starts it again until you ask. The host cleans up its temporary files within about a minute."
	wordsRemoved  = "You removed it from the node. Nothing starts it again until you ask."
	wordsRemoving = "It is being removed from the node. Nothing starts it again until you ask."
)

func stoppedTopology(host, reason string) shelves.Topology {
	return shelves.Topology{Node: host, State: shelves.HostStopped, NeedsRetry: true, Reason: reason, Fix: "Try again starts it again."}
}

// stop ends the start of the broker of host that a person stopped, at once, and holds it until the person's Try again.
// It does something only when a start is really under way and no removal runs: a late or a second press changes nothing.
// It returns whether a start was ended.
func (d *drives) stop(host string) bool {
	d.mu.Lock()
	cancel := d.running[host]
	if cancel == nil || d.removing[host] {
		d.mu.Unlock()
		return false
	}
	if d.held == nil {
		d.held = map[string]shelves.Topology{}
	}
	d.held[host] = stoppedTopology(host, wordsCanceled)
	d.mu.Unlock()
	cancel(errStopped)
	return true
}

// errRemovalRunning is the answer to a removal that is asked while another one runs on the host.
var errRemovalRunning = errors.New("a removal is already running on this node")

// remove runs a removal of the kept broker of host. While it runs, a start under way ends and no view starts another:
// the host is held as being removed. A removal that worked keeps the host stopped until Try again; one that failed puts
// the state back as it was. A second removal is refused.
func (d *drives) remove(host string, run func() (string, error)) error {
	d.mu.Lock()
	if d.removing[host] {
		d.mu.Unlock()
		return errRemovalRunning
	}
	if d.removing == nil {
		d.removing = map[string]bool{}
	}
	if d.held == nil {
		d.held = map[string]shelves.Topology{}
	}
	d.removing[host] = true
	before, hadHeld := d.held[host]
	d.held[host] = stoppedTopology(host, wordsRemoving)
	cancel := d.running[host]
	d.mu.Unlock()
	if cancel != nil {
		cancel(errRemoved)
	}
	reason, err := run()
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.removing, host)
	switch {
	case err == nil:
		d.held[host] = stoppedTopology(host, reason)
		delete(d.hosts, host)
	case hadHeld:
		d.held[host] = before
	default:
		delete(d.held, host)
	}
	return err
}

// forget drops what is kept of host, and what held its start back. A removal that runs keeps its hold.
func (d *drives) forget(host string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.removing[host] {
		return
	}
	delete(d.held, host)
	if r := d.hosts[host]; r != nil {
		select {
		case <-r.done:
			delete(d.hosts, host)
		default:
		}
	}
}

// releaseSlot gives back the place that the read of host holds among maxDriveReads: a host that waits for the upload
// place or uploads must not keep a host with a kept copy waiting.
func (d *drives) releaseSlot(host string) {
	d.mu.Lock()
	release := d.slots[host]
	d.mu.Unlock()
	if release != nil {
		release()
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
