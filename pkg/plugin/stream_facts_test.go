package plugin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// The host's checks read the facts of the records of the live stream, not of Get or Enumerate alone: each observation
// of every kind that checks judge carries the facts that Enumerate gives the same record (CephChecksProof: the stream
// had none, and every check said that a value it reads is missing).
func TestTheStreamCarriesTheFacts(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	pinned, _ := h.pinned(ctx, t, "lab")
	factsOf := func(d *resource.DerivedFacts) string {
		if d == nil || len(d.Facts) == 0 {
			return ""
		}
		raw, err := json.Marshal(d.Facts)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, typ := range []string{typeCluster, typeHost, typeOSD, typePool} {
		records, err := h.list(pinned, t, "lab", typ)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		for _, r := range records {
			want[r.Reference.Address.ID] = factsOf(r.Derived)
		}
		stream, err := h.client.OpenSourceStream(pinned, resource.SourceOpenRequest{
			SessionID: "facts-" + typ, Generation: "g1", Target: target("lab", typ, resource.QueryScope{}), Mode: resource.SourceModeSnapshotAndUpdates,
			Acquisition: resource.SourceAcquisition{Kind: resource.SourceAcquisitionEnumerate},
			Limits:      resource.SourceLimits{MaxFrameBytes: 1 << 20, MaxBatchItems: 100},
			Binding:     resource.RepresentationBinding{Representation: nativeRepresentation()},
		})
		if err != nil {
			t.Fatal(err)
		}
		var observations []resource.SourceObservation
		for {
			frame, err := stream.Recv()
			if err != nil {
				t.Fatalf("%s: %v", typ, err)
			}
			if frame.Snapshot != nil {
				observations = append(observations, frame.Snapshot.Observations...)
			}
			if frame.SnapshotEnd != nil {
				break
			}
		}
		stream.Close()
		if len(observations) == 0 || len(observations) != len(records) {
			t.Fatalf("%s: %d observations, %d records", typ, len(observations), len(records))
		}
		withFacts := 0
		for _, o := range observations {
			// A pool and the cluster are named for a person: a pool by its name, the cluster by the connection's
			// (CephChecksProof: the findings named them "50" and by the fsid).
			name := ""
			if o.DisplayName != nil {
				name = *o.DisplayName
			}
			switch body := bodyOfObservation(t, o); typ {
			case typePool:
				if name != body["name"] || name == "" {
					t.Errorf("pool %s is named %q, its name is %v", o.Record.Reference.Address.ID, name, body["name"])
				}
			case typeCluster:
				if name != "Lab" {
					t.Errorf("the cluster is named %q", name)
				}
			}
			got := factsOf(o.Derived)
			if got != want[o.Record.Reference.Address.ID] {
				t.Errorf("%s %s: the stream's facts %q, Enumerate's %q", typ, o.Record.Reference.Address.ID, got, want[o.Record.Reference.Address.ID])
			}
			if got != "" {
				withFacts++
			}
		}
		if withFacts == 0 {
			t.Errorf("%s: no observation carries facts", typ)
		}
	}
}

// The facts of the design (upmap-leftover, single-point) come from the placement engine, kept for as long as the OSD
// map and the PGs are the same (CephChecksProof: upmap-leftover was unknown for ever on a healthy cluster).
func TestTheDesignFactsOfASession(t *testing.T) {
	s := &session{}
	snap := squidSettled(t)
	if _, ok := s.problemsOf(snap).Cluster["upmapLeftover"]; !ok {
		t.Fatal("no upmapLeftover")
	}
	next := *snap
	next.Seq++
	if _, ok := s.problemsOf(&next).Cluster["upmapLeftover"]; !ok {
		t.Fatal("no upmapLeftover in the next snapshot")
	}
}
