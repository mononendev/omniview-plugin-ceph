package plugin

import (
	"strings"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// providerID is the resource provider, equal to the plugin id.
const providerID = "ceph"

// The query dimension of every type: the id selects one record, so a page reads one object without listing the kind.
const dimensionID = "id"

// Representation of every body. Its revision changes when a body changes in a way a reader of the old one cannot read.
const (
	representationID  = "native"
	representationRev = "1"
	catalogRevision   = "1"
)

// Resource type ids. They are opaque to the host; the UI and the saved state of a window use these exact strings.
const (
	typeCluster    = "ceph::v1::Cluster"
	typeHost       = "ceph::v1::Host"
	typeOSD        = "ceph::v1::OSD"
	typePool       = "ceph::v1::Pool"
	typeBucket     = "ceph::v1::CrushBucket"
	typeRule       = "ceph::v1::CrushRule"
	typePG         = "ceph::v1::PlacementGroup"
	typeMonitor    = "ceph::v1::Monitor"
	typeManager    = "ceph::v1::Manager"
	typeMDS        = "ceph::v1::MetadataServer"
	typeFilesystem = "ceph::v1::Filesystem"
)

// kind is one resource type, served from the snapshot of a cluster.
type kind struct {
	typ         string
	display     string
	plural      string
	noun        string
	shortNames  []string
	description string
	// part is the part that gives the kind its records. While it has no data the kind has no list: an empty list is not
	// the answer to a part that was denied, is unsupported or has not been read.
	part  cluster.Part
	build func(*cluster.Snapshot) ([]entry, error)
	// find reads one record that the list may not hold; nil means the list is all there is.
	find func(*cluster.Snapshot, string) (entry, bool, error)
	// cut says that the list of the snapshot is cut: the real number of records and why; nil when it never is.
	cut func(*cluster.Snapshot) (total int, reason string, cut bool)
	// own is set on a kind of the storage explorer (storage.go): the program that reads it. Such a kind is served from
	// the session's store, not from the snapshot, and is not read when the connection starts.
	own           cephcmd.Program
	keys          []link.KeyField
	relationships []resource.RelationshipDescriptor
	presentation  *resource.TypePresentation
}

func col(id, title string, cell resource.CellKind, priority int, path ...string) resource.ColumnHint {
	return resource.ColumnHint{ID: id, Title: title, Path: path, Cell: cell, Priority: priority}
}

var (
	healthRoles = map[string]string{"HEALTH_OK": resource.StatusRoleHealthy, "HEALTH_WARN": resource.StatusRoleAttention, "HEALTH_ERR": resource.StatusRoleError}
	osdRoles    = map[string]string{
		"up/in": resource.StatusRoleHealthy, "up/out": resource.StatusRoleAttention,
		"down/in": resource.StatusRoleError, "down/out": resource.StatusRoleStopped, "destroyed": resource.StatusRoleStopped,
	}
)

func relationship(typ resource.RelationshipType, target, label, inverse, cardinality string, path ...string) resource.RelationshipDescriptor {
	return resource.RelationshipDescriptor{
		Type: typ, TargetType: target, Label: label, InverseLabel: inverse, Cardinality: cardinality, Direction: resource.EdgeOutgoing,
		Extractor:       &resource.RelationshipExtractor{Method: resource.MethodFieldPath, FieldPath: strings.Join(path, ".")},
		TargetScope:     []resource.ScopeEntry{},
		ScopeExtractors: []resource.ScopeExtractor{},
	}
}

var kinds = []*kind{
	{
		typ: typeCluster, display: "Cluster", plural: "Clusters", noun: "cluster", shortNames: []string{"ceph"},
		description: "The Ceph cluster: its health, capacity, throughput, recovery and the state of every part that is read.",
		part:        cluster.PartStatus, build: func(s *cluster.Snapshot) ([]entry, error) { return buildCluster(s, nil) },
		keys: []link.KeyField{{Kind: link.KindCephFSID, Path: "keys.fsid"}},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("health", "Health", resource.CellKindStatus, 0, "health", "status"),
				col("fsid", "FSID", resource.CellKindText, 0, "fsid"),
				col("release", "Release", resource.CellKindText, 0, "release", "name"),
			},
			StatusField: resource.FieldPath{"health", "status"}, StatusRoles: healthRoles, Group: "cluster",
		},
	},
	{
		typ: typeHost, display: "Host", plural: "Hosts", noun: "host", shortNames: []string{"host"},
		description: "A CRUSH host bucket with its OSDs.",
		part:        cluster.PartOSDMap, build: buildHosts,
		keys: []link.KeyField{{Kind: link.KindCephHost, Path: "keys.host"}},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("osds", "OSDs", resource.CellKindNumber, 0, "osd_count"),
				col("up", "Up", resource.CellKindNumber, 0, "osds_up"),
				col("in", "In", resource.CellKindNumber, 1, "osds_in"),
			},
			Group: "cluster",
		},
	},
	{
		typ: typeOSD, display: "OSD", plural: "OSDs", noun: "OSD", shortNames: []string{"osd"},
		description: "An object storage daemon with its state, usage and device.",
		part:        cluster.PartOSDMap, build: buildOSDs,
		relationships: []resource.RelationshipDescriptor{relationship(resource.RelMemberOf, typeHost, "is on host", "has OSD", "many-to-one", "refs", "host")},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("status", "Status", resource.CellKindStatus, 0, "status"),
				col("host", "Host", resource.CellKindText, 0, "host"),
				col("class", "Class", resource.CellKindText, 0, "class"),
				col("utilization", "Used %", resource.CellKindNumber, 0, "utilization"),
				col("pgs", "PGs", resource.CellKindNumber, 1, "pgs"),
			},
			StatusField: resource.FieldPath{"status"}, StatusRoles: osdRoles, Group: "storage",
		},
	},
	{
		typ: typePool, display: "Pool", plural: "Pools", noun: "pool", shortNames: []string{"pool"},
		description: "A pool with its redundancy, CRUSH rule, placement groups and usage.",
		part:        cluster.PartOSDMap, build: buildPools,
		keys:          []link.KeyField{{Kind: link.KindCephPool, Path: "keys.pool"}},
		relationships: []resource.RelationshipDescriptor{relationship(resource.RelUses, typeRule, "uses rule", "used by", "many-to-one", "refs", "rule")},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("type", "Type", resource.CellKindText, 0, "type"),
				col("size", "Size", resource.CellKindNumber, 0, "size"),
				col("min_size", "Min size", resource.CellKindNumber, 1, "min_size"),
				col("pg_num", "PGs", resource.CellKindNumber, 0, "pg_num"),
				col("stored", "Stored", resource.CellKindNumber, 0, "stored"),
				col("rule", "Rule", resource.CellKindText, 1, "rule_name"),
			},
			Group: "storage",
		},
	},
	{
		typ: typeBucket, display: "CRUSH Bucket", plural: "CRUSH Buckets", noun: "CRUSH bucket", shortNames: []string{"bucket"},
		description: "A bucket of the CRUSH hierarchy: a root, a datacenter, a rack or a host.",
		part:        cluster.PartOSDMap, build: buildBuckets,
		relationships: []resource.RelationshipDescriptor{relationship(resource.RelMemberOf, typeBucket, "is in bucket", "holds bucket", "many-to-one", "refs", "parent")},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("type", "Type", resource.CellKindText, 0, "type"),
				col("weight", "Weight", resource.CellKindNumber, 0, "weight"),
				col("alg", "Algorithm", resource.CellKindText, 1, "alg"),
			},
			Group: "crush",
		},
	},
	{
		typ: typeRule, display: "CRUSH Rule", plural: "CRUSH Rules", noun: "CRUSH rule", shortNames: []string{"rule"},
		description: "A CRUSH rule: where the copies or chunks of a pool are placed.",
		part:        cluster.PartOSDMap, build: buildRules,
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("type", "Type", resource.CellKindText, 0, "type"),
				col("root", "Root", resource.CellKindText, 0, "root"),
				col("class", "Class", resource.CellKindText, 1, "class"),
				col("failure_domain", "Failure domain", resource.CellKindText, 0, "failure_domain"),
			},
			Group: "crush",
		},
	},
	{
		typ: typePG, display: "Placement Group", plural: "Placement Groups", noun: "placement group", shortNames: []string{"pg"},
		description: "A placement group that is not exactly active+clean. Any placement group is found by its id.",
		part:        cluster.PartPGs, build: buildPGs, find: findPG, cut: cutPGs,
		relationships: []resource.RelationshipDescriptor{relationship(resource.RelMemberOf, typePool, "is in pool", "has placement group", "many-to-one", "refs", "pool")},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("id", "ID", resource.CellKindText, 0, "id"),
				col("state", "State", resource.CellKindText, 0, "state"),
				col("acting_primary", "Primary", resource.CellKindNumber, 1, "acting_primary"),
			},
			Group: "storage",
		},
	},
	{
		typ: typeMonitor, display: "Monitor", plural: "Monitors", noun: "monitor", shortNames: []string{"mon"},
		description: "A monitor and whether it is in quorum.",
		part:        cluster.PartMons, build: buildMons,
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("rank", "Rank", resource.CellKindNumber, 0, "rank"),
				col("in_quorum", "In quorum", resource.CellKindBool, 0, "in_quorum"),
			},
			Group: "daemons",
		},
	},
	{
		typ: typeManager, display: "Manager", plural: "Managers", noun: "manager", shortNames: []string{"mgr"},
		description: "A manager daemon, active or standby.",
		part:        cluster.PartMgrs, build: buildMgrs,
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("active", "Active", resource.CellKindBool, 0, "active"),
			},
			Group: "daemons",
		},
	},
	{
		typ: typeMDS, display: "Metadata Server", plural: "Metadata Servers", noun: "metadata server", shortNames: []string{"mds"},
		description: "A metadata server and its rank in a file system, or standby.",
		part:        cluster.PartFS, build: buildMDSs,
		relationships: []resource.RelationshipDescriptor{relationship(resource.RelMemberOf, typeFilesystem, "serves file system", "is served by", "many-to-one", "refs", "filesystem")},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("filesystem", "File system", resource.CellKindText, 0, "filesystem"),
				col("rank", "Rank", resource.CellKindNumber, 0, "rank"),
				col("state", "State", resource.CellKindText, 0, "state"),
			},
			Group: "daemons",
		},
	},
	{
		typ: typeFilesystem, display: "File System", plural: "File Systems", noun: "file system", shortNames: []string{"fs"},
		description: "A CephFS file system with its pools.",
		part:        cluster.PartFS, build: buildFilesystems,
		relationships: []resource.RelationshipDescriptor{
			relationship(resource.RelUses, typePool, "stores metadata in", "holds metadata of", "many-to-one", "refs", "metadata_pool"),
			relationship(resource.RelUses, typePool, "stores data in", "holds data of", "many-to-many", "refs", "data_pools"),
		},
		presentation: &resource.TypePresentation{
			Columns: []resource.ColumnHint{
				col("name", "Name", resource.CellKindText, 0, "name"),
				col("max_mds", "Max MDS", resource.CellKindNumber, 0, "max_mds"),
			},
			Group: "daemons",
		},
	},
}

func kindByType(typ string) (*kind, bool) {
	for _, k := range kinds {
		if k.typ == typ {
			return k, true
		}
	}
	return nil, false
}

func scopeAny() resource.QueryScope {
	return resource.QueryScope{{Dimension: dimensionID, Match: resource.ScopeAny}}
}

func nativeRepresentation() resource.Representation {
	return resource.Representation{ID: representationID, Revision: representationRev}
}

// resourceType declares the kind for the cluster with the given fsid.
func (k *kind) resourceType(fsid string) resource.ResourceType {
	operations := []resource.Operation{resource.OperationGet, resource.OperationEnumerate}
	if k.typ == typeCluster {
		operations = append(operations, resource.OperationAction) // the accepted risks (accepted.go)
	}
	capabilities := make([]resource.Capability, 0, len(operations)+1)
	for _, op := range operations {
		capabilities = append(capabilities, resource.Capability{Operation: op, Scope: scopeAny()})
	}
	capabilities = append(capabilities, resource.Capability{Operation: resource.OperationSourceUpdates, Scope: scopeAny(), Guarantee: resource.ContinuityBestEffort})
	return resource.ResourceType{
		Type:                  k.typ,
		DisplayName:           k.display,
		Description:           k.description,
		Plural:                k.plural,
		ShortNames:            k.shortNames,
		IdentityDimensions:    []resource.Dimension{},
		QueryDimensions:       []resource.Dimension{{Name: dimensionID, SelectsID: true}},
		Representations:       []resource.Representation{nativeRepresentation()},
		DefaultRepresentation: representationID,
		Capabilities:          capabilities,
		AcquireOnConnect:      k.own == "",
		// The fsid is a fact about the cluster itself, the same through every connection and credential.
		Environment:  []resource.EnvironmentIdentity{{Scheme: "ceph.fsid.v1", ID: fsid, Strength: resource.EnvironmentStrong, Exclusive: true}},
		Keys:         k.keys,
		Presentation: k.presentation,
		Facts:        factFields[k.typ],
	}
}

// registration binds the callbacks of the kind; it matches resourceType.
func (k *kind) registration() resource.Registration[session] {
	if k.own != "" {
		return resource.Registration[session]{
			Type: k.typ, Get: k.storageGet, Enumerate: k.storageEnumerate, Source: k.storageSource, ErrorClassifier: classifier{},
		}
	}
	return resource.Registration[session]{
		Type:            k.typ,
		Get:             k.get,
		Enumerate:       k.enumerate,
		Source:          k.source,
		ErrorClassifier: classifier{},
	}
}
