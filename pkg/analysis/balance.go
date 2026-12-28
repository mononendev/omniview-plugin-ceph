package analysis

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// Reason explains a finding.
type Reason struct {
	Code     string   `json:"code"`
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
}

// Finding kinds of an OSD, most severe first.
const (
	FindingFull         = "full"
	FindingBackfillFull = "backfillfull"
	FindingNearFull     = "nearfull"
	FindingOverfull     = "overfull"  // above its class mean by more than UnbalancedPoints
	FindingUnderfull    = "underfull" // below its class mean by more than UnbalancedPoints
)

var findingRank = map[string]int{FindingFull: 0, FindingBackfillFull: 1, FindingNearFull: 2, FindingOverfull: 3, FindingUnderfull: 4}

// UnbalancedPoints is the deviation from the mean utilisation of a device
// class, in percentage points, above which an OSD counts as unbalanced.
const UnbalancedPoints = 5.0

// OSDFinding is a full or unbalanced OSD with its reasons.
type OSDFinding struct {
	OSD         int32    `json:"osd"`
	Host        string   `json:"host,omitempty"`
	Class       string   `json:"class,omitempty"`
	Utilization float64  `json:"utilization"` // percent
	Kind        string   `json:"kind"`
	Reasons     []Reason `json:"reasons"`
}

// ClassBalance summarises one device class.
type ClassBalance struct {
	Class  string  `json:"class"`
	OSDs   int     `json:"osds"`
	Mean   float64 `json:"mean"` // percent
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	StdDev float64 `json:"stddev"`
}

// BalanceReport lists full and unbalanced OSDs.
type BalanceReport struct {
	Classes  []ClassBalance `json:"classes"`
	Findings []OSDFinding   `json:"findings"` // most severe first, at most MaxFindings
	Total    int            `json:"total"`
	// Cluster lists reasons that apply to every finding (balancer off,
	// data still moving, pools with few PGs).
	Cluster   []Reason `json:"cluster"`
	Truncated bool     `json:"truncated"`
	Missing   string   `json:"missing,omitempty"`
}

// MaxFindings bounds BalanceReport.Findings.
const MaxFindings = 200

// fullKind is FindingFull, FindingBackfillFull or FindingNearFull for an OSD that is used util percent, or "" below
// every ratio.
func fullKind(r *cluster.Ratios, util float64) string {
	switch u := util / 100; {
	case u >= r.Full:
		return FindingFull
	case u >= r.BackfillFull:
		return FindingBackfillFull
	case u >= r.NearFull:
		return FindingNearFull
	}
	return ""
}

// Balance finds near-full, backfill-full, full and unbalanced OSDs.
func Balance(snap *cluster.Snapshot) *BalanceReport {
	out := &BalanceReport{Classes: []ClassBalance{}, Findings: []OSDFinding{}, Cluster: []Reason{}}
	if snap.Ratios == nil {
		out.Missing = "no full ratios (OSD map part missing or ratios not set)"
		return out
	}
	type row struct {
		o    *cluster.OSD
		util float64
	}
	byClass := map[string][]row{}
	for i := range snap.OSDs {
		o := &snap.OSDs[i]
		if o.Utilization == nil || o.KB == nil || *o.KB == 0 || !o.Exists || !o.In {
			continue
		}
		byClass[o.Class] = append(byClass[o.Class], row{o, *o.Utilization})
	}
	if len(byClass) == 0 {
		out.Missing = "no OSD usage (" + string(snap.Part(cluster.PartUsage).State) + ")"
		return out
	}
	// PGs per TiB of CRUSH weight, median per class.
	pgDensity := map[string]float64{}
	for c, rows := range byClass {
		var d []float64
		for _, r := range rows {
			if r.o.PGs != nil && r.o.CrushWeight != nil && *r.o.CrushWeight > 0 {
				d = append(d, float64(*r.o.PGs)/(*r.o.CrushWeight))
			}
		}
		if len(d) > 0 {
			slices.Sort(d)
			pgDensity[c] = d[len(d)/2]
		}
	}
	for _, c := range slices.Sorted(maps.Keys(byClass)) {
		rows := byClass[c]
		cb := ClassBalance{Class: c, OSDs: len(rows), Min: math.Inf(1), Max: math.Inf(-1)}
		for _, r := range rows {
			cb.Mean += r.util
			cb.Min = min(cb.Min, r.util)
			cb.Max = max(cb.Max, r.util)
		}
		cb.Mean /= float64(len(rows))
		for _, r := range rows {
			cb.StdDev += (r.util - cb.Mean) * (r.util - cb.Mean)
		}
		cb.StdDev = math.Sqrt(cb.StdDev / float64(len(rows)))
		out.Classes = append(out.Classes, cb)

		for _, r := range rows {
			kind := fullKind(snap.Ratios, r.util)
			switch {
			case kind != "":
			case r.util-cb.Mean > UnbalancedPoints:
				kind = FindingOverfull
			case cb.Mean-r.util > UnbalancedPoints:
				kind = FindingUnderfull
			}
			if kind == "" {
				continue
			}
			out.Total++
			out.Findings = append(out.Findings, OSDFinding{OSD: r.o.ID, Host: r.o.Host, Class: r.o.Class,
				Utilization: r.util, Kind: kind, Reasons: osdReasons(snap, r.o, cb, pgDensity[c])})
		}
	}
	slices.SortFunc(out.Findings, func(a, b OSDFinding) int {
		if c := cmp.Compare(findingRank[a.Kind], findingRank[b.Kind]); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Utilization, a.Utilization); c != 0 {
			return c
		}
		return cmp.Compare(a.OSD, b.OSD)
	})
	if len(out.Findings) > MaxFindings {
		out.Findings, out.Truncated = out.Findings[:MaxFindings], true
	}
	out.Cluster = clusterBalanceReasons(snap)
	return out
}

func pct(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) + "%" }

func osdReasons(snap *cluster.Snapshot, o *cluster.OSD, cb ClassBalance, density float64) []Reason {
	var out []Reason
	util := *o.Utilization
	if util/100 >= snap.Ratios.NearFull {
		ratio := snap.Ratios.NearFull
		name := "nearfull"
		switch {
		case util/100 >= snap.Ratios.Full:
			ratio, name = snap.Ratios.Full, "full"
		case util/100 >= snap.Ratios.BackfillFull:
			ratio, name = snap.Ratios.BackfillFull, "backfillfull"
		}
		out = append(out, Reason{Code: "ratio", Text: fmt.Sprintf("%s used, at or above the %s ratio %s", pct(util), name, pct(ratio*100)),
			Evidence: []string{"utilization " + pct(util), name + "_ratio " + strconv.FormatFloat(ratio, 'f', 2, 64)}})
	}
	out = append(out, Reason{Code: "deviation", Text: fmt.Sprintf("%s used against a mean of %s for class %q", pct(util), pct(cb.Mean), cb.Class),
		Evidence: []string{fmt.Sprintf("class %q: %d OSDs, min %s, max %s", cb.Class, cb.OSDs, pct(cb.Min), pct(cb.Max))}})
	if o.PGs != nil && o.CrushWeight != nil && *o.CrushWeight > 0 && density > 0 {
		expected := density * *o.CrushWeight
		if dev := float64(*o.PGs)/expected - 1; math.Abs(dev) > 0.1 {
			out = append(out, Reason{Code: "pg_count",
				Text:     fmt.Sprintf("holds %d PGs, about %.0f expected for its CRUSH weight (the balancer evens PG counts)", *o.PGs, expected),
				Evidence: []string{fmt.Sprintf("crush weight %.4f", *o.CrushWeight), fmt.Sprintf("class median %.1f PGs per weight unit", density)}})
		}
	}
	if r, ok := crushWeightReason(o); ok {
		out = append(out, r)
	}
	if o.Reweight != nil && *o.Reweight < 1 {
		out = append(out, Reason{Code: "reweight",
			Text:     fmt.Sprintf("reweight %.2f removes part of its CRUSH share", *o.Reweight),
			Evidence: []string{fmt.Sprintf("reweight %.4f", *o.Reweight)}})
	}
	if o.KBUsed != nil && *o.KBUsed > 0 && o.KBUsedOMAP != nil && o.KBUsedMeta != nil {
		meta := *o.KBUsedOMAP + *o.KBUsedMeta
		if float64(meta) > 0.2*float64(*o.KBUsed) {
			out = append(out, Reason{Code: "metadata",
				Text:     fmt.Sprintf("metadata (omap and BlueStore) takes %s of the used space", pct(100*float64(meta)/float64(*o.KBUsed))),
				Evidence: []string{fmt.Sprintf("kb_used_omap %d", *o.KBUsedOMAP), fmt.Sprintf("kb_used_meta %d", *o.KBUsedMeta)}})
		}
	}
	return out
}

// crushWeightReason says that the CRUSH weight of an OSD does not match the size of its data device. The size is
// bluestore_bdev_size of the metadata; without it, the size that osd df reports, which counts a dedicated DB device
// too, so that an OSD with one is not judged.
func crushWeightReason(o *cluster.OSD) (Reason, bool) {
	if o.CrushWeight == nil {
		return Reason{}, false
	}
	var size float64 // bytes
	switch {
	case o.BdevBytes != nil && *o.BdevBytes > 0:
		size = float64(*o.BdevBytes)
	case o.KB != nil && *o.KB > 0 && (o.DedicatedDB == nil || !*o.DedicatedDB):
		size = float64(*o.KB) * 1024
	default:
		return Reason{}, false
	}
	sizeTiB := size / (1 << 40)
	if d := *o.CrushWeight/sizeTiB - 1; math.Abs(d) <= 0.1 {
		return Reason{}, false
	}
	return Reason{Code: "crush_weight",
		Text:     fmt.Sprintf("CRUSH weight %.3f for a %.3f TiB data device: it receives a share that does not match its size", *o.CrushWeight, sizeTiB),
		Evidence: []string{fmt.Sprintf("crush_weight %.4f", *o.CrushWeight), fmt.Sprintf("data device %.4f TiB", sizeTiB)}}, true
}

func clusterBalanceReasons(snap *cluster.Snapshot) []Reason {
	out := []Reason{}
	if b := snap.Balancer; b != nil && (!b.Active || b.Mode == "none") {
		out = append(out, Reason{Code: "balancer_off", Text: "the balancer is not active, nothing evens out PG counts",
			Evidence: []string{"balancer active " + strconv.FormatBool(b.Active) + ", mode " + b.Mode}})
	} else if b != nil && b.LastResult != "" && b.NoOptimizationNeeded != nil && !*b.NoOptimizationNeeded {
		out = append(out, Reason{Code: "balancer_waiting", Text: "the balancer reports: " + b.LastResult,
			Evidence: []string{"mode " + b.Mode}})
	}
	if r := snap.Recovery; r != nil && r.MisplacedRatio != nil && *r.MisplacedRatio > 0 {
		out = append(out, Reason{Code: "moving", Text: fmt.Sprintf("%s of objects are misplaced and still moving; usage changes until it ends", pct(*r.MisplacedRatio*100)),
			Evidence: []string{fmt.Sprintf("misplaced ratio %.4f", *r.MisplacedRatio)}})
	}
	inOSDs := map[string]int{}
	for _, o := range snap.OSDs {
		if o.Exists && o.In {
			inOSDs[o.Class]++
		}
	}
	all := 0
	for _, n := range inOSDs {
		all += n
	}
	rules := map[int64]cluster.CrushRule{}
	for _, r := range snap.CrushRules {
		rules[r.ID] = r
	}
	for _, p := range snap.Pools {
		n := all
		if c := rules[p.CrushRule].Class; c != "" {
			n = inOSDs[c]
		}
		if n == 0 || p.Used == nil || *p.Used == 0 {
			continue
		}
		perOSD := float64(p.PGNum) * float64(p.Size) / float64(n)
		if perOSD < 20 {
			out = append(out, Reason{Code: "few_pgs",
				Text:     fmt.Sprintf("pool %q has %.1f PG copies per OSD; with so few PGs data cannot spread evenly", p.Name, perOSD),
				Evidence: []string{fmt.Sprintf("pg_num %d, size %d, %d OSDs", p.PGNum, p.Size, n)}})
		}
	}
	return out
}
