package plugin

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/omniviewdev/systems-broker/api/v1"
	"github.com/omniviewdev/systems-broker/pkg/client"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
)

// A host that is still read when the wait of its read ends counts as "reading"; its read goes on for the next view,
// and a view that comes later returns at once.
func TestAHostStillReadingDoesNotHoldTheAnswer(t *testing.T) {
	t.Parallel()
	d := &drives{wait: 50 * time.Millisecond}
	release := make(chan struct{})
	read := func() shelves.Topology {
		<-release
		return shelves.Topology{Drives: &client.DriveTopology{Batch: &v1.Batch{}}, ReadAt: time.Now()}
	}
	start := time.Now()
	if got := d.read(context.Background(), "ceph1", time.Time{}, read); got.State != shelves.HostReading || got.Drives != nil {
		t.Fatalf("first view %+v", got)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("the view waited %s", time.Since(start))
	}
	start = time.Now()
	if got := d.read(context.Background(), "ceph1", time.Time{}, read); got.State != shelves.HostReading || time.Since(start) > 20*time.Millisecond {
		t.Fatalf("a later view waited %s: %+v", time.Since(start), got)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := d.read(context.Background(), "ceph1", time.Time{}, read); got.Drives != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the read that went on was not kept")
}

// A read that has finished is used every time, also after its wait ended: an ended timer does not race the result.
func TestAFinishedReadIsNeverStillReading(t *testing.T) {
	t.Parallel()
	d := &drives{wait: time.Millisecond}
	read := func() shelves.Topology {
		time.Sleep(20 * time.Millisecond)
		return shelves.Topology{Drives: &client.DriveTopology{Batch: &v1.Batch{}}, ReadAt: time.Now()}
	}
	d.read(context.Background(), "ceph1", time.Time{}, read)
	time.Sleep(50 * time.Millisecond)
	for i := range 200 {
		if got := d.read(context.Background(), "ceph1", time.Time{}, read); got.Drives == nil {
			t.Fatalf("view %d: %+v", i, got)
		}
	}
	// A call whose context has ended also gets a read that has finished.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := d.read(ctx, "ceph1", time.Time{}, read); got.Drives == nil {
		t.Fatalf("ended context: %+v", got)
	}
}

// At most maxDriveReads hosts are read at once, whatever the number of hosts.
func TestAtMostFourHostsAreReadAtOnce(t *testing.T) {
	t.Parallel()
	d := &drives{wait: 5 * time.Second}
	var now, most atomic.Int32
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			d.read(context.Background(), "ceph"+strconv.Itoa(i), time.Time{}, func() shelves.Topology {
				n := now.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(20 * time.Millisecond)
				now.Add(-1)
				return shelves.Topology{Drives: &client.DriveTopology{Batch: &v1.Batch{}}, ReadAt: time.Now()}
			})
		})
	}
	wg.Wait()
	if most.Load() > maxDriveReads || most.Load() == 0 {
		t.Fatalf("%d hosts were read at once", most.Load())
	}
}

// An OSD view reads the hosts that shared a shelf with the OSD's host at their last read, and those never read.
func TestAnOSDViewReadsTheHostsThatMayShareItsShelves(t *testing.T) {
	t.Parallel()
	d := &drives{}
	topo := func(ids ...string) shelves.Topology {
		b := &v1.Batch{}
		for _, id := range ids {
			b.Records = append(b.Records, &v1.Record{Id: id, Value: &v1.Record_Enclosure{Enclosure: &v1.Enclosure{LogicalIdentifier: new(uint64(1))}}})
		}
		return shelves.Topology{Drives: &client.DriveTopology{Batch: b}, ReadAt: time.Now()}
	}
	d.remember("ceph1", topo("enclosure/a"))
	d.remember("ceph2", topo("enclosure/a", "enclosure/b"))
	d.remember("ceph3", topo("enclosure/c"))
	got := d.peers("ceph1", []string{"ceph1", "ceph2", "ceph3", "ceph4"})
	if !slices.Equal(got, []string{"ceph2", "ceph4"}) {
		t.Fatalf("peers %v", got)
	}
	if got := d.peers("ceph5", []string{"ceph1", "ceph5"}); !slices.Equal(got, []string{"ceph1"}) {
		t.Fatalf("peers of a host never read %v", got)
	}
}

// An OSD id asked for before the OSD map is read is "being read", not "not found" (PullRunner F5).
func TestAnOSDAskedForBeforeTheMapIsReadIsNotDenied(t *testing.T) {
	t.Parallel()
	early := &cluster.Snapshot{Parts: map[cluster.Part]cluster.Status{cluster.PartOSDMap: {State: cluster.StatePending}}}
	if codeOf(noSuchOSD(early)) != "UNAVAILABLE" {
		t.Fatalf("before the map: %v", noSuchOSD(early))
	}
	read := &cluster.Snapshot{Parts: map[cluster.Part]cluster.Status{cluster.PartOSDMap: {State: cluster.StateOK, DataAt: time.Now()}}}
	if codeOf(noSuchOSD(read)) != "NOT_FOUND" {
		t.Fatalf("after the map: %v", noSuchOSD(read))
	}
}
