package plugin

import (
	"strconv"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
	"github.com/omniviewdev/plugin-sdk/pkg/types"
	sdkmetric "github.com/omniviewdev/plugin-sdk/pkg/v1/metric"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The finite metrics are what the newest snapshot holds, and nothing else: one value for each target, with the time the
// cluster was read for it. The plugin keeps no history and fills no gap, so only the `current` shape is offered. A value
// the cluster did not report is `missing`, which is not zero; a part that was refused is `denied`; a part the release
// lacks is `unsupported`; a part that could not be read yet is `failed`.

const (
	metricPluginID = "ceph"
	maxTargets     = 256
	// maxSampleAge is how old a value may be and still count as current: more than two refreshes of a quiet cluster.
	maxSampleAge = 2 * time.Minute

	unitBytes          = "bytes"
	unitBytesPerSecond = "bytes_per_second"
	unitCountPerSecond = "count_per_second"
	unitCount          = "count"
	unitRatio          = "ratio"
	unitPercent        = "percent"
	shapeCurrent       = "current"

	statusOK          = "ok"
	statusMissing     = "missing"
	statusUnsupported = "unsupported"
	statusDenied      = "denied"
	statusFailed      = "failed"
)

type metricDef struct {
	id, name, unit, description string
	// part is the part the value is read in.
	part cluster.Part
	// value returns the value of the entity with the id, and whether the entity is in the snapshot. A nil value with a
	// found entity is a value the cluster did not report.
	value func(s *cluster.Snapshot, id string) (value *float64, found bool)
}

func fromUint(p *uint64) *float64 {
	if p == nil {
		return nil
	}
	return new(float64(*p))
}

// fromKiB converts a size in KiB, which is how `osd df` reports it, to bytes.
func fromKiB(p *uint64) *float64 {
	if p == nil {
		return nil
	}
	return new(float64(*p) * 1024)
}

func clusterValue(pick func(*cluster.Snapshot) *float64) func(*cluster.Snapshot, string) (*float64, bool) {
	return func(s *cluster.Snapshot, id string) (*float64, bool) {
		if id != s.FSID {
			return nil, false
		}
		return pick(s), true
	}
}

func capacityOf(pick func(*cluster.Capacity) *uint64) func(*cluster.Snapshot) *float64 {
	return func(s *cluster.Snapshot) *float64 {
		if s.Capacity == nil {
			return nil
		}
		return fromUint(pick(s.Capacity))
	}
}

func clientRate(pick func(cluster.Rates) *uint64) func(*cluster.Snapshot) *float64 {
	return func(s *cluster.Snapshot) *float64 {
		if s.IO == nil {
			return nil
		}
		return fromUint(pick(s.IO.Client))
	}
}

func recoveryRate(pick func(cluster.RecoveryRates) *uint64) func(*cluster.Snapshot) *float64 {
	return func(s *cluster.Snapshot) *float64 {
		if s.IO == nil {
			return nil
		}
		return fromUint(pick(s.IO.Recovery))
	}
}

func recoveryRatio(pick func(*cluster.Recovery) *float64) func(*cluster.Snapshot) *float64 {
	return func(s *cluster.Snapshot) *float64 {
		if s.Recovery == nil {
			return nil
		}
		return pick(s.Recovery)
	}
}

func poolValue(pick func(cluster.Pool) *float64) func(*cluster.Snapshot, string) (*float64, bool) {
	return func(s *cluster.Snapshot, id string) (*float64, bool) {
		for _, p := range s.Pools {
			if strconv.FormatInt(p.ID, 10) == id {
				return pick(p), true
			}
		}
		return nil, false
	}
}

func poolRate(pick func(cluster.Rates) *uint64) func(*cluster.Snapshot, string) (*float64, bool) {
	return poolValue(func(p cluster.Pool) *float64 {
		if p.IO == nil {
			return nil
		}
		return fromUint(pick(*p.IO))
	})
}

func osdValue(pick func(cluster.OSD) *float64) func(*cluster.Snapshot, string) (*float64, bool) {
	return func(s *cluster.Snapshot, id string) (*float64, bool) {
		for _, o := range s.OSDs {
			name := o.Name
			if name == "" {
				name = "osd." + strconv.Itoa(int(o.ID))
			}
			if name == id {
				return pick(o), true
			}
		}
		return nil, false
	}
}

var metricsByType = map[string][]metricDef{
	typeCluster: {
		{"capacity_total", "Raw capacity", unitBytes, "Raw capacity of all OSDs.", cluster.PartStatus, clusterValue(capacityOf(func(c *cluster.Capacity) *uint64 { return c.TotalBytes }))},
		{"capacity_used", "Raw used", unitBytes, "Raw space in use, with replication and coding.", cluster.PartStatus, clusterValue(capacityOf(func(c *cluster.Capacity) *uint64 { return c.UsedBytes }))},
		{"capacity_avail", "Raw available", unitBytes, "Raw space available.", cluster.PartStatus, clusterValue(capacityOf(func(c *cluster.Capacity) *uint64 { return c.AvailBytes }))},
		{"stored", "Stored by clients", unitBytes, "Data stored by clients, before replication and coding.", cluster.PartStatus, clusterValue(capacityOf(func(c *cluster.Capacity) *uint64 { return c.DataBytes }))},
		{"read_bytes", "Client read throughput", unitBytesPerSecond, "Bytes read by clients per second.", cluster.PartStatus, clusterValue(clientRate(func(r cluster.Rates) *uint64 { return r.ReadBytesSec }))},
		{"write_bytes", "Client write throughput", unitBytesPerSecond, "Bytes written by clients per second.", cluster.PartStatus, clusterValue(clientRate(func(r cluster.Rates) *uint64 { return r.WriteBytesSec }))},
		{"read_ops", "Client read IOPS", unitCountPerSecond, "Read operations of clients per second.", cluster.PartStatus, clusterValue(clientRate(func(r cluster.Rates) *uint64 { return r.ReadOpsSec }))},
		{"write_ops", "Client write IOPS", unitCountPerSecond, "Write operations of clients per second.", cluster.PartStatus, clusterValue(clientRate(func(r cluster.Rates) *uint64 { return r.WriteOpsSec }))},
		{"recovery_bytes", "Recovery throughput", unitBytesPerSecond, "Bytes recovered per second.", cluster.PartStatus, clusterValue(recoveryRate(func(r cluster.RecoveryRates) *uint64 { return r.BytesSec }))},
		{"recovery_objects", "Recovery objects", unitCountPerSecond, "Objects recovered per second.", cluster.PartStatus, clusterValue(recoveryRate(func(r cluster.RecoveryRates) *uint64 { return r.ObjectsSec }))},
		{"degraded", "Degraded objects", unitRatio, "Fraction of objects with fewer copies than wanted.", cluster.PartStatus, clusterValue(recoveryRatio(func(r *cluster.Recovery) *float64 { return r.DegradedRatio }))},
		{"misplaced", "Misplaced objects", unitRatio, "Fraction of objects that are not where CRUSH wants them.", cluster.PartStatus, clusterValue(recoveryRatio(func(r *cluster.Recovery) *float64 { return r.MisplacedRatio }))},
	},
	typePool: {
		{"stored", "Stored", unitBytes, "Data stored by clients, before replication and coding.", cluster.PartPoolUsage, poolValue(func(p cluster.Pool) *float64 { return fromUint(p.Stored) })},
		{"used", "Used", unitBytes, "Raw space the pool uses.", cluster.PartPoolUsage, poolValue(func(p cluster.Pool) *float64 { return fromUint(p.Used) })},
		{"max_avail", "Available", unitBytes, "Space that clients can still write to the pool.", cluster.PartPoolUsage, poolValue(func(p cluster.Pool) *float64 { return fromUint(p.MaxAvail) })},
		{"objects", "Objects", unitCount, "Objects in the pool.", cluster.PartPoolUsage, poolValue(func(p cluster.Pool) *float64 { return fromUint(p.Objects) })},
		{"percent_used", "Used fraction", unitRatio, "Fraction of the pool's capacity in use.", cluster.PartPoolUsage, poolValue(func(p cluster.Pool) *float64 { return p.PercentUsed })},
		{"read_bytes", "Read throughput", unitBytesPerSecond, "Bytes read per second.", cluster.PartPoolIO, poolRate(func(r cluster.Rates) *uint64 { return r.ReadBytesSec })},
		{"write_bytes", "Write throughput", unitBytesPerSecond, "Bytes written per second.", cluster.PartPoolIO, poolRate(func(r cluster.Rates) *uint64 { return r.WriteBytesSec })},
		{"read_ops", "Read IOPS", unitCountPerSecond, "Read operations per second.", cluster.PartPoolIO, poolRate(func(r cluster.Rates) *uint64 { return r.ReadOpsSec })},
		{"write_ops", "Write IOPS", unitCountPerSecond, "Write operations per second.", cluster.PartPoolIO, poolRate(func(r cluster.Rates) *uint64 { return r.WriteOpsSec })},
	},
	typeOSD: {
		{"size", "Size", unitBytes, "Size of the OSD's device.", cluster.PartUsage, osdValue(func(o cluster.OSD) *float64 { return fromKiB(o.KB) })},
		{"used", "Used", unitBytes, "Space in use on the OSD.", cluster.PartUsage, osdValue(func(o cluster.OSD) *float64 { return fromKiB(o.KBUsed) })},
		{"avail", "Available", unitBytes, "Space available on the OSD.", cluster.PartUsage, osdValue(func(o cluster.OSD) *float64 { return fromKiB(o.KBAvail) })},
		{"utilization", "Utilization", unitPercent, "Percent of the OSD's size in use.", cluster.PartUsage, osdValue(func(o cluster.OSD) *float64 { return o.Utilization })},
		{"pgs", "Placement groups", unitCount, "Placement groups the OSD holds.", cluster.PartUsage, osdValue(func(o cluster.OSD) *float64 {
			if o.PGs == nil {
				return nil
			}
			return new(float64(*o.PGs))
		})},
	},
}

func metricSource(connection string) sdkmetric.MetricSourceRef {
	return sdkmetric.MetricSourceRef{PluginID: metricPluginID, ConnectionID: connection, Native: true}
}

func metricCatalog(pc *types.PluginContext, req sdkmetric.ResourceMetricsCatalogRequest) (*sdkmetric.ResourceMetricsCatalog, error) {
	if pc == nil || pc.Context == nil || pc.Connection == nil || pc.Connection.ID == "" {
		return nil, resource.NewError("INVALID_REQUEST", "Metrics need a caller context and a connection.")
	}
	source := metricSource(pc.Connection.ID)
	if req.Source != source {
		return nil, resource.NewError("INVALID_REQUEST", "The catalog source does not match the selected connection.")
	}
	out := &sdkmetric.ResourceMetricsCatalog{Source: source, MaxTargets: maxTargets, MaxSampleAge: maxSampleAge}
	for _, m := range metricsByType[req.ResourceKey] {
		out.Metrics = append(out.Metrics, sdkmetric.FiniteMetricDescriptor{
			ID: m.id, Name: m.name, ResourceKey: req.ResourceKey, Unit: m.unit, Shapes: []string{shapeCurrent}, Description: m.description,
		})
	}
	return out, pc.Context.Err()
}

func partResult(st cluster.Status) (status, message string) {
	switch st.State {
	case cluster.StateDenied:
		return statusDenied, "The cluster refused the commands that read this value."
	case cluster.StateUnsupported:
		return statusUnsupported, "This cluster does not offer the commands that read this value."
	case cluster.StatePending:
		if why := cluster.CauseWords(st.Cause); why != "" {
			return statusFailed, "This value cannot be read now: " + why + "."
		}
		return statusFailed, "This value is being read from the cluster."
	default:
		if why := cluster.CauseWords(st.Cause); why != "" {
			return statusFailed, "This value could not be read: " + why + "."
		}
		return statusFailed, "This value could not be read from the cluster."
	}
}

// metricResults answers every pair of the query from one snapshot.
func metricResults(snap *cluster.Snapshot, q sdkmetric.ResourceMetricsQuery) *sdkmetric.ResourceMetricsResponse {
	resp := &sdkmetric.ResourceMetricsResponse{Complete: true, Warnings: []string{}}
	for _, target := range q.Targets {
		defs := metricsByType[target.Reference.Address.Type]
		for _, id := range q.MetricIDs {
			result := sdkmetric.ResourceMetricResult{ResourceToken: target.Token, MetricID: id, IdentityScope: "name"}
			var def *metricDef
			for i := range defs {
				if defs[i].id == id {
					def = &defs[i]
				}
			}
			if def == nil {
				result.Status, result.Message = statusUnsupported, "This type has no such metric."
				resp.Results = append(resp.Results, result)
				continue
			}
			st := snap.Part(def.part)
			value, found := def.value(snap, target.Reference.Address.ID)
			switch {
			case !st.HasData():
				result.Status, result.Message = partResult(st)
			case !found:
				result.Status, result.Message = statusMissing, "The cluster has no such object."
			case value == nil:
				result.Status, result.Message = statusMissing, "The cluster did not report this value."
			default:
				at := st.DataAt
				result.Status, result.Value, result.ObservedAt = statusOK, value, &at
				if st.State != cluster.StateOK {
					result.Message = "This value is not current; it was read at the time given."
					if why := cluster.CauseWords(st.Cause); why != "" {
						result.Message = "This value is not current (" + why + "); it was read at the time given."
					}
				}
			}
			resp.Results = append(resp.Results, result)
		}
	}
	return resp
}

func registerMetrics(plugin *sdk.Plugin, sessions *registry) error {
	return sdkmetric.RegisterPlugin(plugin, sdkmetric.PluginOpts{
		ProviderInfo:               sdkmetric.ProviderInfo{ID: metricPluginID, Name: "Ceph", Icon: "SiCeph", Description: "Capacity, throughput and usage of a Ceph cluster, its pools and OSDs, as the cluster last reported them"},
		ResourceMetricsCatalogFunc: metricCatalog,
		QueryResourcesFunc: func(pc *types.PluginContext, q sdkmetric.ResourceMetricsQuery) (*sdkmetric.ResourceMetricsResponse, error) {
			if pc == nil || pc.Context == nil || pc.Connection == nil || pc.Connection.ID == "" {
				return nil, resource.NewError("INVALID_REQUEST", "Metrics need a caller context and a connection.")
			}
			if q.Source != metricSource(pc.Connection.ID) {
				return nil, resource.NewError("INVALID_REQUEST", "The query source does not match the selected connection.")
			}
			if q.Shape != shapeCurrent {
				return nil, resource.NewError("UNSUPPORTED", "Only current values are offered: the plugin keeps no history.")
			}
			s, ok := sessions.get(pc.Connection.ID)
			if !ok {
				return nil, resource.NewError("UNAVAILABLE", "The connection is not started.")
			}
			snap, err := s.newest()
			if err != nil {
				return nil, classifier{}.ClassifyError(err)
			}
			return metricResults(snap, q), pc.Context.Err()
		},
	})
}
