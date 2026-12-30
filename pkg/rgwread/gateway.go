package rgwread

import (
	"context"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// gatewayPool says whether a pool belongs to an object gateway: the application rgw, or the names a gateway makes
// (".rgw.root", "<zone>.rgw.meta", ...).
func gatewayPool(p cluster.Pool) bool {
	return slices.Contains(p.Applications, "rgw") || strings.HasPrefix(p.Name, ".rgw.") || strings.Contains(p.Name, ".rgw.")
}

// zonePrefixes are the zones the pools name: "<zone>" of "<zone>.rgw.meta".
func zonePrefixes(pools []cluster.Pool) []string {
	var zones []string
	for _, p := range pools {
		if zone, ok := strings.CutSuffix(p.Name, ".rgw.meta"); ok && zone != "" && !slices.Contains(zones, zone) {
			zones = append(zones, zone)
		}
	}
	slices.Sort(zones)
	return zones
}

// Gateway says whether the cluster has an object gateway. The pools of the snapshot decide: with none, no command is
// run, because radosgw-admin on a cluster without a gateway tries to create the default zone. The service map is not
// part of the snapshot, so Daemons stays 0. With pools, the realms, zone groups and zones are read.
func (r *Reader) Gateway(ctx context.Context, snap *cluster.Snapshot) storage.Gateway {
	g := storage.Gateway{Realms: []string{}, Zonegroups: []string{}, Zones: []string{}}
	if snap == nil {
		g.Part = storage.Part{State: storage.StateFailed, Reason: "The cluster is not read yet, so it is not known whether it has an object gateway."}
		return g
	}
	var pools []cluster.Pool
	for _, p := range snap.Pools {
		if gatewayPool(p) {
			pools = append(pools, p)
		}
	}
	if len(pools) == 0 {
		g.Part = storage.Part{State: storage.StateNone, Reason: "The cluster has no pool of an object gateway (application rgw, names .rgw.*)."}
		return g
	}
	g.Present = true
	type result struct {
		names *cephcmd.RGWNames
		at    string
		err   error
	}
	read := func(key string, c cephcmd.Command[*cephcmd.RGWNames]) result {
		v, at, err := cached(ctx, r, key, func(ctx context.Context) (*cephcmd.RGWNames, error) { return run(ctx, r, c) })
		return result{v, stamp(at), err}
	}
	realms := read("realm", cephcmd.RGWRealmList())
	groups := read("zonegroup", cephcmd.RGWZonegroupList())
	zones := read("zone", cephcmd.RGWZoneList())
	var failed []string
	var first error
	for _, x := range []struct {
		name string
		res  result
		to   *[]string
	}{{"realms", realms, &g.Realms}, {"zone groups", groups, &g.Zonegroups}, {"zones", zones, &g.Zones}} {
		if x.res.err != nil {
			failed = append(failed, x.name)
			if first == nil {
				first = x.res.err
			}
			continue
		}
		*x.to = x.res.names.Names
		g.Part.ReadAt = x.res.at
	}
	g.Part.State = storage.StateOK
	switch {
	case len(failed) == 3:
		g.Part = PartOf(first, "The list of realms, zone groups and zones", false)
	case len(failed) > 0:
		p := PartOf(first, "The list of "+strings.Join(failed, " and "), false)
		g.Part.State, g.Part.Reason = storage.StatePartial, p.Reason
	}
	// The default is an id, not a name: the zone is a name only when the list has one, or the pools name one.
	switch {
	case len(g.Zones) == 1:
		g.Zone = g.Zones[0]
	case zones.err != nil || len(g.Zones) == 0:
		if z := zonePrefixes(pools); len(z) == 1 {
			g.Zone = z[0]
		}
	}
	return g
}

// HasGateway says whether a pool of the snapshot belongs to an object gateway; Gateway runs no command without one.
func HasGateway(snap *cluster.Snapshot) bool {
	return snap != nil && slices.ContainsFunc(snap.Pools, gatewayPool)
}
