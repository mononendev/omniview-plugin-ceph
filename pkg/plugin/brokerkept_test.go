//go:build !windows

package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	v1 "github.com/omniviewdev/systems-broker/api/v1"
	"github.com/omniviewdev/systems-broker/pkg/bootstrap"
	"github.com/omniviewdev/systems-broker/pkg/client"
	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// fakeBrokers are the brokers of hosts that a test drives: how each start goes, what a node holds, and what was asked.
type fakeBrokers struct {
	mu       sync.Mutex
	acquire  func(ctx context.Context, host string) (hostLease, error)
	statuses map[string]nodebroker.Status
	acquired map[string]int
	retried  []string
	checks   atomic.Int32
	removals []nodebroker.RemoveScope
	kept     nodebroker.Kept
	keptErr  error
	// afterRemoval is what the node holds once a removal worked.
	afterRemoval nodebroker.Kept
}

func (f *fakeBrokers) Acquire(ctx context.Context, host string) (hostLease, error) {
	f.mu.Lock()
	if f.acquired == nil {
		f.acquired = map[string]int{}
	}
	f.acquired[host]++
	acquire := f.acquire
	f.mu.Unlock()
	return acquire(ctx, host)
}

func (f *fakeBrokers) Status(host string) nodebroker.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statuses[host]
}

func (f *fakeBrokers) set(host string, st nodebroker.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statuses == nil {
		f.statuses = map[string]nodebroker.Status{}
	}
	f.statuses[host] = st
}

func (f *fakeBrokers) count(host string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquired[host]
}

func (f *fakeBrokers) Retry(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retried = append(f.retried, host)
}

func (f *fakeBrokers) CheckKept(context.Context, string) (nodebroker.Kept, error) {
	f.checks.Add(1)
	return f.kept, f.keptErr
}

func (f *fakeBrokers) RemoveKept(_ context.Context, _ string, scope nodebroker.RemoveScope) (nodebroker.Kept, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removals = append(f.removals, scope)
	if f.afterRemoval.State != "" {
		return f.afterRemoval, f.keptErr
	}
	return nodebroker.Kept{State: nodebroker.KeptNone}, f.keptErr
}

func (f *fakeBrokers) Close() {}

type fakeLease struct{}

func (fakeLease) DriveTopology(context.Context) (*client.DriveTopology, error) {
	return &client.DriveTopology{Batch: &v1.Batch{}}, nil
}
func (fakeLease) Release() {}

// labSession is a session of a lab with n hosts whose brokers are the fake's, with fast waits.
func labSession(t *testing.T, n int, extra string, fake *fakeBrokers) (*session, []string) {
	t.Helper()
	c := sshdtest.NewCluster(t)
	c.Extra = extra
	for i := range n {
		c.Add("n"+string(rune('1'+i)), testFSID)
	}
	spec := c.Spec(connections.RunPlain)
	acc, err := sshrunner.NewAccess(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(acc.Manager.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &session{spec: spec, acc: acc, brokers: fake, life: ctx}
	s.drives = drives{wait: 10 * time.Second, settle: 30 * time.Millisecond, poll: 10 * time.Millisecond, stall: time.Minute}
	return s, acc.NodeNames()
}

func startingUpload(sent, total int64, rate float64) nodebroker.Status {
	return nodebroker.Status{State: nodebroker.Starting, Phase: nodebroker.PhaseUploading, BytesSent: sent, BytesTotal: total, Rate: rate}
}

// One host uploads its broker for a long time while another is read: the answer comes with the read host and shows the
// other as uploading, with how far it is, in the words that both plugins use. The upload is not begun again, and its
// host is shown when it ends.
func TestAHostThatUploadsDoesNotHoldBackTheOnesThatAreRead(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	fake := &fakeBrokers{}
	fake.acquire = func(ctx context.Context, host string) (hostLease, error) {
		if !strings.HasPrefix(host, "n1") {
			return fakeLease{}, nil
		}
		select {
		case <-release:
			return fakeLease{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s, hosts := labSession(t, 2, "broker: {enabled: true}\n", fake)
	fake.set(hosts[0], startingUpload(2_400_000, 6_200_000, 95_000))

	begun := time.Now()
	out := s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	if took := time.Since(begun); took > 3*time.Second {
		t.Fatalf("the answer waited %s for the upload", took)
	}
	if out[hosts[1]].Drives == nil {
		t.Fatalf("the host that is read is not shown: %+v", out[hosts[1]])
	}
	up := out[hosts[0]]
	if up.State != shelves.HostReading || up.Upload == nil || up.Upload.Sent != 2_400_000 || up.Upload.Total != 6_200_000 || up.Upload.SecondsLeft != 0 {
		t.Fatalf("the uploading host: %+v %+v", up, up.Upload)
	}
	// A first rate says little: no time left before the upload has gone on for 10 s.
	if want := "Uploading the broker: 2.4 of 6.2 MB"; up.Reason != want {
		t.Fatalf("reason %q, want %q", up.Reason, want)
	}
	s.drives.mu.Lock()
	// 2.4 MB in 11 s: 218 kB/s over the whole upload, so far.
	s.drives.uploads[hosts[0]].since = time.Now().Add(-11 * time.Second)
	s.drives.mu.Unlock()
	late := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if want := "Uploading the broker: 2.4 of 6.2 MB, about 20 s left"; late.Reason != want || late.Upload.SecondsLeft != 20 {
		t.Fatalf("reason %q, want %q", late.Reason, want)
	}

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		out = s.topologies(context.Background(), hosts, brokerOn, time.Time{})
		if out[hosts[0]].Drives != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the host was not shown after its upload: %+v", out[hosts[0]])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := fake.count(hosts[0]); n != 1 {
		t.Fatalf("the upload was begun %d times", n)
	}
}

// An upload that goes on is not cut by its age, however long, and one that stops showing a sign of life is ended and
// waits for the person: no view begins it again.
func TestAnUploadIsCutByItsSilenceAndNeverByItsAge(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	var sent atomic.Int64
	fake.acquire = func(ctx context.Context, host string) (hostLease, error) {
		if strings.HasPrefix(host, "n1") {
			// Bytes arrive for six times the stall, then the broker is there.
			end := time.After(600 * time.Millisecond)
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-end:
					return fakeLease{}, nil
				case <-tick.C:
					fake.set(host, startingUpload(sent.Add(1000), 1_000_000, 1000))
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			}
		}
		fake.set(host, startingUpload(10, 1_000_000, 0))
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s, hosts := labSession(t, 2, "broker: {enabled: true}\n", fake)
	s.drives.stall = 100 * time.Millisecond

	// The silent host ends first, and the answer does not wait for the one that uploads: it is read again until the
	// upload ends, and shows no failure while bytes arrive.
	begun := time.Now()
	var out map[string]shelves.Topology
	for {
		out = s.topologies(context.Background(), hosts, brokerOn, time.Time{})
		if out[hosts[0]].Drives != nil {
			break
		}
		if got := out[hosts[0]]; got.State != shelves.HostReading || time.Since(begun) > 5*time.Second {
			t.Fatalf("an upload that made progress for 6 stalls was cut: %+v", got)
		}
	}
	if time.Since(begun) < 500*time.Millisecond {
		t.Fatalf("the upload ended after %s: the test did not run six stalls", time.Since(begun))
	}
	if n := fake.count(hosts[0]); n != 1 {
		t.Fatalf("the upload was begun %d times", n)
	}
	silent := out[hosts[1]]
	if silent.State != "failed" || !silent.NeedsRetry || !strings.Contains(silent.Reason, "showed no sign of life for 100ms") {
		t.Fatalf("the silent upload: %+v", silent)
	}
	// Views that come later do not begin it again.
	for range 3 {
		s.topologies(context.Background(), hosts[1:], brokerOn, time.Time{})
	}
	if n := fake.count(hosts[1]); n != 1 {
		t.Fatalf("the silent upload was begun %d times", n)
	}
	// The person's Try again lets it begin again.
	s.drives.forget(hosts[1])
	s.topologies(context.Background(), hosts[1:], brokerOn, time.Time{})
	if n := fake.count(hosts[1]); n != 2 {
		t.Fatalf("after Try again the upload was begun %d times", n)
	}
}

// A person stops an upload: it ends at once, says so, and nothing begins it again before the person says Try again.
func TestAPersonStopsAnUploadAndNothingBeginsItAgain(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	begun := make(chan struct{}, 4)
	fake.acquire = func(ctx context.Context, host string) (hostLease, error) {
		begun <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	fake.set(hosts[0], startingUpload(1000, 6_200_000, 1000))
	s.drives.wait = 20 * time.Millisecond

	if out := s.topologies(context.Background(), hosts, brokerOn, time.Time{}); out[hosts[0]].State != shelves.HostReading {
		t.Fatalf("not reading: %+v", out[hosts[0]])
	}
	<-begun
	stopped := time.Now()
	if !s.drives.stop(hosts[0]) {
		t.Fatal("the stop found no start")
	}
	var got shelves.Topology
	for range 200 {
		s.drives.wait = 2 * time.Second
		if got = s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]; got.State == shelves.HostStopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got.State != shelves.HostStopped || !got.NeedsRetry || !strings.Contains(got.Reason, "You canceled its start") || strings.Contains(got.Reason, "nothing behind") || !strings.Contains(got.Reason, "within about a minute") {
		t.Fatalf("after the stop: %+v", got)
	}
	if time.Since(stopped) > 2*time.Second {
		t.Fatalf("the stop took %s", time.Since(stopped))
	}
	for range 3 {
		s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	}
	if n := fake.count(hosts[0]); n != 1 {
		t.Fatalf("a view began the stopped upload again: %d starts", n)
	}
	s.drives.forget(hosts[0])
	s.drives.wait = 20 * time.Millisecond
	s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	<-begun
	if n := fake.count(hosts[0]); n != 2 {
		t.Fatalf("after Try again: %d starts", n)
	}
}

// A failure shows the library's own reason and advice, whatever the cause; after two failures the node waits for the
// person, whose Try again reaches the brokers and begins the next start.
func TestAFailureShowsTheLibrarysReasonAndTwoFailuresWaitForTheOperson(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	failure := &sshaccess.Error{Class: nodebroker.ClassStart, Title: "Broker did not start", Message: "The link to n1 stalled: 1.2 of 6.2 MB arrived in 30 s.", Suggestion: "Try again when the link is faster."}
	fake.acquire = func(context.Context, string) (hostLease, error) { return nil, failure }
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)

	first := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if first.State != "failed" || first.Reason != "Broker did not start: The link to n1 stalled: 1.2 of 6.2 MB arrived in 30 s." || first.Fix != "Try again when the link is faster." {
		t.Fatalf("first failure: %+v", first)
	}
	if first.NeedsRetry {
		t.Fatalf("one failed upload waits for the person: %+v", first)
	}
	// The second failed upload: the library says that only the person's Retry starts it again.
	fake.set(hosts[0], nodebroker.Status{State: nodebroker.Failed, NeedsRetry: true})
	second := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if !second.NeedsRetry || second.State != string(nodebroker.Failed) || second.Reason != first.Reason {
		t.Fatalf("second failure: %+v", second)
	}
	retry := mustValue(t, map[string]any{"host": hosts[0], "at": 1})
	if _, err := s.runShelvesAction(context.Background(), resource.ActionRequest{Action: actionShelvesRetry, Input: retry}); err != nil {
		t.Fatal(err)
	}
	if len(fake.retried) != 1 || fake.retried[0] != hosts[0] {
		t.Fatalf("Retry reached the brokers as %v", fake.retried)
	}
	fake.set(hosts[0], nodebroker.Status{State: nodebroker.Idle})
	fake.acquire = func(context.Context, string) (hostLease, error) { return fakeLease{}, nil }
	if got := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]; got.Drives == nil {
		t.Fatalf("after Try again: %+v", got)
	}
	if n := fake.count(hosts[0]); n != 3 {
		t.Fatalf("%d starts", n)
	}
}

// With keep_broker off and an old copy on the node, a person's check finds it and offers the removal: the state is
// asked only by that press, and no view of the shelves asks it.
func TestAnOldCopyIsFoundByThePersonsCheckAndNoViewAsks(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	fake.acquire = func(context.Context, string) (hostLease, error) { return fakeLease{}, nil }
	fake.kept = nodebroker.Kept{State: nodebroker.KeptKept, Version: "v0.4.0", Size: 16_123_456, OwnReference: true}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	if s.spec.SSH.Broker.KeepBroker {
		t.Fatal("the option is on")
	}
	for range 3 {
		s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	}
	if fake.checks.Load() != 0 || len(fake.removals) != 0 {
		t.Fatalf("views asked the node: %d checks, %d removals", fake.checks.Load(), len(fake.removals))
	}
	out := s.runBrokerActionAnswer(t, actionBrokerKept, map[string]any{"host": hosts[0]})
	if out["state"] != "kept" || out["text"] != "Broker kept on the node: v0.4.0, 16.1 MB" || out["removable"] != true || false {
		t.Fatalf("check: %v", out)
	}
	if fake.checks.Load() != 1 {
		t.Fatalf("%d checks", fake.checks.Load())
	}
	// Only another version there: the person may remove the directory.
	fake.kept = nodebroker.Kept{State: nodebroker.KeptForeignVersion, OwnReference: true}
	out = s.runBrokerActionAnswer(t, actionBrokerKept, map[string]any{"host": hosts[0]})
	if out["text"] != "Another version of the broker is on the node" || out["removable"] != true || false {
		t.Fatalf("foreign: %v", out)
	}
	out = s.runBrokerActionAnswer(t, actionBrokerRemove, map[string]any{"host": hosts[0]})
	if len(fake.removals) != 1 || fake.removals[0] != nodebroker.RemoveOwn || out["text"] != "Not kept on the node" || out["removable"] != false {
		t.Fatalf("removal: %v %v", fake.removals, out)
	}
}

func (s *session) runBrokerActionAnswer(t *testing.T, action string, input map[string]any) map[string]any {
	t.Helper()
	return s.runBrokerActionAnswerWith(t, context.Background(), action, input)
}

func (s *session) runBrokerActionAnswerWith(t *testing.T, ctx context.Context, action string, input map[string]any) map[string]any {
	t.Helper()
	value, err := s.runBrokerAction(ctx, resource.ActionRequest{Action: action, Input: mustValue(t, input)})
	if err != nil {
		t.Fatal(err)
	}
	native, err := resource.NativeFromValue(value)
	if err != nil {
		t.Fatal(err)
	}
	return native.(map[string]any)
}

// The words of the node's state are the same in both plugins; a copy that was not stored says why, as the node said.
func TestTheWordsOfTheKeptBroker(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kept      nodebroker.Kept
		text      string
		removable bool
	}{
		{nodebroker.Kept{State: nodebroker.KeptKept, Version: "v0.4.0", Size: 6_200_000, OwnReference: true}, "Broker kept on the node: v0.4.0, 6.2 MB", true},
		{nodebroker.Kept{State: nodebroker.KeptKept, Version: "v0.4.0", Size: 6_200_000}, wordsOthersUse, false},
		{nodebroker.Kept{State: nodebroker.KeptNone}, "Not kept on the node", false},
		{nodebroker.Kept{State: nodebroker.KeptNone, Start: bootstrap.KeptResult{Outcome: bootstrap.KeptNotStored, Reason: bootstrap.KeptNoSpace}}, "Not kept on the node: the file system of the SSH account's home directory has no space left for it", false},
		{nodebroker.Kept{State: nodebroker.KeptNone, Start: bootstrap.KeptResult{Outcome: bootstrap.KeptNotStored}}, "Not kept on the node: the node gave no reason", false},
		{nodebroker.Kept{State: nodebroker.KeptNone, Start: bootstrap.KeptResult{Outcome: bootstrap.KeptNotStored, Reason: bootstrap.KeptUnsafe}}, "Not kept on the node: the home directory of the SSH account, or the directory the broker is kept in, is not private to that account", false},
		{nodebroker.Kept{State: nodebroker.KeptForeignVersion, OwnReference: true}, "Another version of the broker is on the node", true},
		{nodebroker.Kept{State: nodebroker.KeptForeignVersion}, "Other programs or computers use this copy. Remove it there. If none of them exists any more, delete the directory .systems-broker-kept-v1 in the home directory of the SSH account.", false},
		{nodebroker.Kept{State: nodebroker.KeptUnknown}, "The node did not say whether the broker is kept on it", false},
	} {
		if text, removable := keptWords(c.kept); text != c.text || removable != c.removable {
			t.Errorf("%+v: %q %v", c.kept, text, removable)
		}
	}
}

// The broker section's actions are for people: no agent and no palette is offered them, they are hidden, and the removal
// is a destructive action that the host confirms. The same holds in every registration of the cluster.
func TestTheRemovalOfTheKeptBrokerIsNotOfferedToAgents(t *testing.T) {
	check := func(where string, actions []sdkaction.Descriptor) {
		t.Helper()
		seen := 0
		for i := range actions {
			d := &actions[i]
			if !isBrokerAction(d.ID) {
				continue
			}
			seen++
			if d.AgentEligible() {
				t.Errorf("%s: %s is eligible for agents", where, d.ID)
			}
			if !d.Hidden || d.Presentation == nil || d.Presentation.Agent == nil || *d.Presentation.Agent || d.Presentation.Palette == nil || *d.Presentation.Palette || d.Presentation.AgentOnly {
				t.Errorf("%s: %s is offered to agents or menus: %+v", where, d.ID, d.Presentation)
			}
			if d.ID == actionBrokerRemove && (d.Effect != sdkaction.EffectDestructive || d.Confirmation == nil || d.Label != "Remove from the node") {
				t.Errorf("%s: the removal is not confirmed: %+v", where, d)
			}
		}
		if seen != 3 {
			t.Errorf("%s: %d broker actions", where, seen)
		}
	}
	check("descriptors", brokerDescriptors())
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	reg, err := h.provider.resolveRegistration(ctx, resource.AccessRoute{Connection: "lab"}, typeCluster)
	if err != nil {
		t.Fatal(err)
	}
	check("registration", reg.Actions)
	// No other type, and no connection action, carries them.
	for _, typ := range []string{typeOSD, typePool} {
		other, err := h.provider.resolveRegistration(ctx, resource.AccessRoute{Connection: "lab"}, typ)
		if err != nil {
			t.Fatal(err)
		}
		for i := range other.Actions {
			if isBrokerAction(other.Actions[i].ID) {
				t.Errorf("%s carries %s", typ, other.Actions[i].ID)
			}
		}
	}
	for _, d := range h.provider.connectionActions().Actions {
		if isBrokerAction(d.ID) {
			t.Errorf("the connection carries %s", d.ID)
		}
	}
}

// The actions refuse a host that is no SSH host of the connection, and a connection without the broker, before they
// ask a node anything.
func TestTheBrokerActionsAskNoNodeThatIsNotTheirs(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	for _, action := range []string{actionBrokerKept, actionBrokerRemove, actionBrokerStop} {
		if _, err := s.runBrokerAction(context.Background(), resource.ActionRequest{Action: action, Input: mustValue(t, map[string]any{"host": "elsewhere.example", "scope": "own"})}); err == nil {
			t.Errorf("%s was accepted for a host that is no node of the connection", action)
		}
	}
	// The server takes no scope from a page: the removal is always this installation's own.
	for _, scope := range []string{"all", "own", "everything"} {
		if _, err := s.runBrokerAction(context.Background(), resource.ActionRequest{Action: actionBrokerRemove, Input: mustValue(t, map[string]any{"host": hosts[0], "scope": scope})}); err == nil {
			t.Errorf("a scope %q from the page was accepted", scope)
		}
	}
	off, _ := labSession(t, 1, "", fake)
	if _, err := off.runBrokerAction(context.Background(), resource.ActionRequest{Action: actionBrokerKept, Input: mustValue(t, map[string]any{"host": hosts[0]})}); err == nil {
		t.Error("a connection without the broker was asked")
	}
	if fake.checks.Load() != 0 || len(fake.removals) != 0 {
		t.Fatalf("a node was asked: %d checks, %d removals", fake.checks.Load(), len(fake.removals))
	}
}

// The time left is rounded and told as the Proxmox VE plugin tells it: seconds below 90, minutes above; and not for an
// upload that has hardly begun.
func TestTheTimeLeftIsShownLateAndRounded(t *testing.T) {
	t.Parallel()
	at := func(sent int64, rate float64, age time.Duration) *shelves.Upload {
		st := startingUpload(sent, 6_000_000, rate)
		return uploadOf(&st, age, rate, 0)
	}
	for _, c := range []struct {
		up   *shelves.Upload
		left int
	}{
		{at(1_000_000, 100_000, 5*time.Second), 0},       // too young
		{at(200_000, 10_000, 20*time.Second), 0},         // under 5 %
		{at(1_000_000, 100_000, 20*time.Second), 50},     // 50 s
		{at(5_000_000-30_000, 1_000, 20*time.Second), 0}, // 1030 s: above 15 minutes
		{at(5_500_000, 20_000, 20*time.Second), 25},
		{at(5_000_000, 22_000, 20*time.Second), 46 + 4},
		{at(5_900_000, 5_000, 20*time.Second), 20},
	} {
		if c.up.SecondsLeft != c.left {
			t.Errorf("%+v: left %d, want %d", c.up, c.up.SecondsLeft, c.left)
		}
	}
	if got := uploadWords(&shelves.Upload{Phase: "uploading", Sent: 1_000_000, Total: 6_000_000, SecondsLeft: 120}); got != "Uploading the broker: 1.0 of 6.0 MB, about 2 min left" {
		t.Errorf("%q", got)
	}
	if got := uploadWords(&shelves.Upload{Phase: "uploading", Sent: 1_000_000, Total: 6_000_000, SecondsLeft: 80}); got != "Uploading the broker: 1.0 of 6.0 MB, about 80 s left" {
		t.Errorf("%q", got)
	}
}

// A stop that finds no start under way, or comes twice, changes nothing: the host is not marked as stopped.
func TestALateOrDoubleStopDoesNothing(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	fake.acquire = func(context.Context, string) (hostLease, error) { return fakeLease{}, nil }
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	if s.drives.stop(hosts[0]) {
		t.Fatal("a stop without a start ended one")
	}
	got := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if got.State == shelves.HostStopped || got.Drives == nil {
		t.Fatalf("a late stop marked the host: %+v", got)
	}
}

// A removal that runs ends the start under way and says so, holds the host so that no view starts a new upload, refuses
// a second removal, and puts the state back when it fails; one that worked keeps the host stopped until Try again.
func TestARemovalEndsTheStartAndKeepsTheHostStopped(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	begun := make(chan struct{}, 4)
	fake.acquire = func(ctx context.Context, host string) (hostLease, error) {
		begun <- struct{}{}
		<-ctx.Done()
		// The library ends a start of a removal with its own cancel; ours carries the cause.
		return nil, context.Canceled
	}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	fake.set(hosts[0], startingUpload(1000, 6_200_000, 1000))
	s.drives.wait = 20 * time.Millisecond
	s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	<-begun
	inRemoval := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.drives.remove(hosts[0], func() (string, error) { close(inRemoval); <-release; return wordsRemoved, nil })
	}()
	<-inRemoval
	if err := s.drives.remove(hosts[0], func() (string, error) { return "", nil }); err != errRemovalRunning {
		t.Fatalf("a second removal: %v", err)
	}
	var got shelves.Topology
	s.drives.wait = 2 * time.Second
	for range 200 {
		if got = s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]; got.State == shelves.HostStopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got.State != shelves.HostStopped || !strings.Contains(got.Reason, "being removed") {
		t.Fatalf("during the removal: %+v", got)
	}
	s.drives.forget(hosts[0])
	s.topologies(context.Background(), hosts, brokerOn, time.Time{})
	if n := fake.count(hosts[0]); n != 1 {
		t.Fatalf("a view started an upload during the removal: %d starts", n)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got = s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if got.State != shelves.HostStopped || !strings.Contains(got.Reason, "You removed it from the node") || !got.NeedsRetry {
		t.Fatalf("after the removal: %+v", got)
	}
	s.drives.forget(hosts[0])
	if _, ok := s.drives.heldFor(hosts[0]); ok {
		t.Fatal("Try again kept the hold")
	}
	// A failed removal puts the state back as it was.
	failure := errors.New("no")
	if err := s.drives.remove(hosts[0], func() (string, error) { return "", failure }); err != failure {
		t.Fatalf("failed removal: %v", err)
	}
	if _, ok := s.drives.heldFor(hosts[0]); ok {
		t.Fatal("a failed removal kept the host stopped")
	}
}

// A host that waits for the upload place or uploads gives back its place among the reads, so that a host with a kept
// copy is shown at once beside many uploading ones.
func TestUploadingHostsDoNotHoldTheReadPlaces(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	fake.acquire = func(ctx context.Context, host string) (hostLease, error) {
		if host == "n9" || host == "n8" {
			return fakeLease{}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s, hosts := labSession(t, 9, "broker: {enabled: true}\n", fake)
	for _, h := range hosts[:7] {
		fake.set(h, startingUpload(1000, 6_200_000, 1000))
	}
	s.drives.wait = 10 * time.Second
	// The uploading hosts begin first and fill the places of the reads.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.topologies(ctx, hosts[:7], brokerOn, time.Time{})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		total := 0
		for _, h := range hosts[:7] {
			total += fake.count(h)
		}
		if total >= maxDriveReads {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the uploads did not begin")
		}
	}
	begun := time.Now()
	out := s.topologies(context.Background(), hosts[7:], brokerOn, time.Time{})
	if out[hosts[8]].Drives == nil || out[hosts[7]].Drives == nil {
		t.Fatalf("the hosts with a kept copy are not shown: %+v %+v", out[hosts[7]].State, out[hosts[8]].State)
	}
	if took := time.Since(begun); took > 8*time.Second {
		t.Fatalf("took %s", took)
	}
}

// A copy that stays after a removal, because another program or computer uses it, is said so, in the words of both
// plugins, and the host stays stopped with those words, without "You removed it" and without a Remove button.
func TestACopyThatStaysAfterARemovalIsSaidSo(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{afterRemoval: nodebroker.Kept{State: nodebroker.KeptKept, Version: "v0.4.0", Size: 6_200_000}}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	out := s.runBrokerActionAnswer(t, actionBrokerRemove, map[string]any{"host": hosts[0]})
	words := "This plugin no longer uses the copy on the node. It stays, because another program or computer uses it."
	if out["text"] != words || out["removable"] != false || out["used_by_others"] != true {
		t.Fatalf("answer %v", out)
	}
	held, ok := s.drives.heldFor(hosts[0])
	if !ok || held.Reason != words+" Nothing starts the broker again until you ask." || strings.Contains(held.Reason, "You removed") {
		t.Fatalf("held %+v", held)
	}
	if fake.removals[0] != nodebroker.RemoveOwn {
		t.Fatalf("scope %v", fake.removals)
	}
}

// A link that stands still keeps the last known state of the upload and says for how long no byte came; bytes that
// arrive again take the words away.
func TestAnUploadOnALinkThatStandsStillSaysForHowLong(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{}
	fake.acquire = func(ctx context.Context, _ string) (hostLease, error) { <-ctx.Done(); return nil, ctx.Err() }
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	s.drives.wait = 20 * time.Millisecond
	fake.set(hosts[0], startingUpload(2_400_000, 6_200_000, 0))
	first := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if strings.Contains(first.Reason, "no answer") {
		t.Fatalf("at once: %q", first.Reason)
	}
	s.drives.mu.Lock()
	s.drives.uploads[hosts[0]].since = time.Now().Add(-60 * time.Second)
	s.drives.uploads[hosts[0]].lastAt = time.Now().Add(-45 * time.Second)
	s.drives.mu.Unlock()
	still := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if still.State != shelves.HostReading || !strings.Contains(still.Reason, "Uploading the broker: 2.4 of 6.2 MB") || !strings.Contains(still.Reason, "; no answer from the node for 45 s") {
		t.Fatalf("a standing link: %+v", still)
	}
	// Only bytes are expected in the uploading phase: a host that connects says only what it does.
	fake.set(hosts[0], nodebroker.Status{State: nodebroker.Starting, Phase: nodebroker.PhaseVerifying, BytesSent: 2_400_000, BytesTotal: 6_200_000})
	if got := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]; strings.Contains(got.Reason, "no answer") {
		t.Fatalf("outside the uploading phase: %q", got.Reason)
	}
	fake.set(hosts[0], startingUpload(2_500_000, 6_200_000, 1000))
	back := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]
	if strings.Contains(back.Reason, "no answer") || !strings.Contains(back.Reason, "2.5 of 6.2 MB") {
		t.Fatalf("link back: %q", back.Reason)
	}
}

// A removal that worked stays removed when the look at the node afterwards fails: no error, the state not known, and no
// new upload.
func TestARemovalThatWorkedStaysRemovedWhenTheCheckAfterItFails(t *testing.T) {
	t.Parallel()
	fake := &fakeBrokers{keptErr: &sshaccess.Error{Class: nodebroker.ClassKeptUnchecked, Title: "Broker copy removed, not checked", Message: "The broker kept on n1 was removed, but the check afterwards failed."},
		afterRemoval: nodebroker.Kept{State: nodebroker.KeptUnknown, Removed: true}}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	out := s.runBrokerActionAnswer(t, actionBrokerRemove, map[string]any{"host": hosts[0]})
	if out["state"] != "unknown" || out["removable"] != false {
		t.Fatalf("answer %v", out)
	}
	held, ok := s.drives.heldFor(hosts[0])
	if !ok || held.State != shelves.HostStopped || !strings.Contains(held.Reason, "the check afterwards got no answer") {
		t.Fatalf("held %+v", held)
	}
	fake.acquire = func(context.Context, string) (hostLease, error) { return fakeLease{}, nil }
	if got := s.topologies(context.Background(), hosts, brokerOn, time.Time{})[hosts[0]]; got.State != shelves.HostStopped || fake.count(hosts[0]) != 0 {
		t.Fatalf("a view started the broker: %+v", got)
	}
}

// The time left comes from the bytes confirmed since the first view over the time since it, not from a short window of
// the library, and is hidden while no byte arrives.
func TestTheTimeLeftIsTheRateOfTheWholeUploadAndHiddenInSilence(t *testing.T) {
	t.Parallel()
	d := &drives{uploads: map[string]*uploadTrack{"n1": {since: time.Now().Add(-40 * time.Second), lastAt: time.Now().Add(-2 * time.Second), lastSent: 1_000_000}}}
	// A burst in the last window says 400 kB/s; the whole upload says 50 kB/s: 4 MB to come take 80 s.
	st := startingUpload(2_000_000, 6_000_000, 400_000)
	age, rate, quiet := d.track("n1", &st)
	if up := uploadOf(&st, age, rate, quiet); up.SecondsLeft != 80 {
		t.Fatalf("left %d, want 80 (rate %.0f, age %s)", up.SecondsLeft, rate, age)
	}
	// Exactly 15 minutes is told, one second more is not.
	st = startingUpload(1_000_000, 1_000_000+900_000, 0)
	if up := uploadOf(&st, 40*time.Second, 1000, 0); up.SecondsLeft != 900 {
		t.Fatalf("at 900 s: %d", up.SecondsLeft)
	}
	st = startingUpload(1_000_000, 1_000_000+901_000, 0)
	if up := uploadOf(&st, 40*time.Second, 1000, 0); up.SecondsLeft != 0 {
		t.Fatalf("at 901 s: %d", up.SecondsLeft)
	}
	st = startingUpload(2_000_000, 6_000_000, 400_000)
	if up := uploadOf(&st, 40*time.Second, 50_000, 15*time.Second); up.SecondsLeft != 0 {
		t.Fatalf("no byte for 15 s, yet left %d", up.SecondsLeft)
	}
}

// Samples of a real upload over 0.9 Mbit/s with 800 ms (the upload began at 14:14:55; 6.4 MB), the same as in the Proxmox VE
// plugin: the time shown is within a factor of 1.5 of the time that was really left. The first megabytes go into the
// buffers of the link at once and arrive late, so a rate that starts after them showed 11 minutes with 55 s to go.
func TestTheTimeLeftOfARealUploadIsWithinAFactorOf1AndAHalf(t *testing.T) {
	t.Parallel()
	const total = 6_400_000
	for _, c := range []struct {
		at      string
		age     time.Duration
		sentMB  float64
		realSec float64
	}{
		{"14:15:28", 33, 2.1, 55}, {"14:15:35", 40, 2.4, 48}, {"14:15:41", 46, 3.0, 42}, {"14:15:45", 50, 3.6, 38},
		{"14:15:52", 57, 4.3, 31}, {"14:15:58", 63, 4.8, 25}, {"14:16:04", 69, 5.3, 19}, {"14:16:11", 76, 5.8, 12}, {"14:16:17", 82, 6.3, 6},
	} {
		sent := int64(c.sentMB * 1e6)
		st := startingUpload(sent, total, 0)
		age := c.age * time.Second
		up := uploadOf(&st, age, float64(sent)/age.Seconds(), 0)
		if up.SecondsLeft == 0 {
			t.Errorf("%s: no time left", c.at)
			continue
		}
		if factor := max(float64(up.SecondsLeft)/c.realSec, c.realSec/float64(up.SecondsLeft)); factor > 1.5 {
			t.Errorf("%s: shown %d s, really %v s (factor %.2f)", c.at, up.SecondsLeft, c.realSec, factor)
		}
	}
}

// The watcher counts the age of an upload from its begin with no page open, runs only while a start is under way, and
// counts again when the bytes sent get fewer.
func TestTheWatcherRunsOnlyWithAStartAndSeesTheBeginOfAnUpload(t *testing.T) {
	old := watcherEvery
	watcherEvery = 10 * time.Millisecond
	t.Cleanup(func() { watcherEvery = old })
	fake := &fakeBrokers{}
	s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
	s.ensureWatch()
	time.Sleep(100 * time.Millisecond)
	if s.watching.Load() {
		t.Fatal("the watcher runs with no start under way")
	}
	fake.set(hosts[0], startingUpload(1000, 6_000_000, 0))
	s.ensureWatch()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s.drives.mu.Lock()
		u := s.drives.uploads[hosts[0]]
		s.drives.mu.Unlock()
		if u != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the watcher did not see the upload")
		}
	}
	fake.set(hosts[0], nodebroker.Status{State: nodebroker.Idle})
	for deadline := time.Now().Add(2 * time.Second); s.watching.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the watcher did not end with the start")
		}
	}
	// Fewer bytes than before: the age begins again.
	d := &drives{uploads: map[string]*uploadTrack{"n1": {since: time.Now().Add(-40 * time.Second), lastAt: time.Now(), lastSent: 3_000_000}}}
	st := startingUpload(1000, 6_000_000, 0)
	if age, _, _ := d.track("n1", &st); age > time.Second {
		t.Fatalf("the age was not reset: %s", age)
	}
}

// A removal is told as failed only when the node answered with a failure or nothing was sent yet; a broken session of the
// removal is not known and the host stays stopped.
func TestARemovalIsFailedOnlyWhenTheNodeAnsweredOrNothingWasSent(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		err    *sshaccess.Error
		failed bool
	}{
		{"the node refused", &sshaccess.Error{Class: nodebroker.ClassKept, Title: "Broker copy not removed", Message: "Some of the kept files could not be removed."}, true},
		{"before the exec", &sshaccess.Error{Class: sshaccess.ClassNetwork, Title: "Node unreachable", Message: "no route"}, true},
		{"the session broke", &sshaccess.Error{Class: nodebroker.ClassKept, Title: "Broker copy not handled", Message: "Failed while removing the broker kept on n1."}, false},
	} {
		fake := &fakeBrokers{keptErr: c.err}
		s, hosts := labSession(t, 1, "broker: {enabled: true}\n", fake)
		value, err := s.runBrokerAction(context.Background(), resource.ActionRequest{Action: actionBrokerRemove, Input: mustValue(t, map[string]any{"host": hosts[0]})})
		held, isHeld := s.drives.heldFor(hosts[0])
		if c.failed {
			if err == nil || isHeld {
				t.Errorf("%s: err %v held %v", c.name, err, isHeld)
			}
			continue
		}
		if err != nil || !isHeld || held.Reason != wordsRemovalUnknown {
			t.Errorf("%s: %v %v %+v", c.name, value, err, held)
		}
	}
}
