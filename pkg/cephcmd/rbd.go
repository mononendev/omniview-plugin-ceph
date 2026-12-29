package cephcmd

import (
	"slices"
)

// The rbd part of the tool table: constructors and the reports they decode. The reports keep the fields the plugin
// shows; the decoders read one JSON value and refuse anything else.

// PoolRef names a pool and a namespace of RBD ("" is the default namespace). Only NewPoolRef makes a valid one.
type PoolRef struct {
	Pool      string
	Namespace string
}

// NewPoolRef checks a pool and a namespace read from the cluster.
func NewPoolRef(pool, namespace string) (PoolRef, error) {
	if !ValidParam(ParamPool, pool) || (namespace != "" && !ValidParam(ParamNamespace, namespace)) {
		return PoolRef{}, &Error{Command: CmdRBDLs, Kind: KindFailed, Detail: "the pool or namespace name is not one the plugin puts in a command"}
	}
	return PoolRef{Pool: pool, Namespace: namespace}, nil
}

// ImageRef names an image in a pool and namespace. Only NewImageRef makes a valid one.
type ImageRef struct {
	PoolRef
	Image string
}

// NewImageRef checks an image name read from the cluster.
func NewImageRef(p PoolRef, image string) (ImageRef, error) {
	if !ValidParam(ParamImage, image) {
		return ImageRef{}, &Error{Command: CmdRBDInfo, Kind: KindFailed, Detail: "the image name is not one the plugin puts in a command"}
	}
	return ImageRef{PoolRef: p, Image: image}, nil
}

func poolCmd[T any](n Name, decode func([]byte) (T, error), p PoolRef) (Command[T], error) {
	args, err := optionArgs(n, p.Pool, p.Namespace)
	if err != nil {
		return Command[T]{}, err
	}
	return newToolCmd(n, decode, args...), nil
}

func imageCmd[T any](n Name, decode func([]byte) (T, error), i ImageRef) (Command[T], error) {
	args, err := optionArgs(n, i.Pool, i.Namespace, i.Image)
	if err != nil {
		return Command[T]{}, err
	}
	return newToolCmd(n, decode, args...), nil
}

// RBDNamespace is one entry of `rbd namespace ls`.
type RBDNamespace struct {
	Name string `json:"name"`
}

// RBDNamespaceLs builds `rbd namespace ls --pool <pool>`.
func RBDNamespaceLs(pool string) (Command[[]RBDNamespace], error) {
	args, err := optionArgs(CmdRBDNamespaceLs, pool)
	if err != nil {
		return Command[[]RBDNamespace]{}, err
	}
	return newToolCmd(CmdRBDNamespaceLs, decodeList[RBDNamespace], args...), nil
}

// RBDLs builds `rbd ls --pool <pool> [--namespace <ns>]`: the names, without opening an image.
func RBDLs(p PoolRef) (Command[[]string], error) { return poolCmd(CmdRBDLs, decodeList[string], p) }

// RBDParent is the parent of a clone in `rbd info`.
type RBDParent struct {
	Pool      string `json:"pool"`
	Namespace string `json:"pool_namespace"`
	Image     string `json:"image"`
	ID        string `json:"id"`
	Snapshot  string `json:"snapshot"`
	Trash     bool   `json:"trash"`
	Overlap   uint64 `json:"overlap"`
}

// RBDMirroring is the mirroring of an image in `rbd info`, present when it is on.
type RBDMirroring struct {
	Mode     string `json:"mode"`
	State    string `json:"state"`
	GlobalID string `json:"global_id"`
	Primary  bool   `json:"primary"`
}

// RBDInfo is `rbd info` of one image: its header.
type RBDInfo struct {
	Name          string        `json:"name"`
	ID            string        `json:"id"`
	Size          uint64        `json:"size"`
	Objects       uint64        `json:"objects"`
	Order         int           `json:"order"`
	ObjectSize    uint64        `json:"object_size"`
	SnapshotCount int           `json:"snapshot_count"`
	Format        int           `json:"format"`
	Features      []string      `json:"features"`
	OpFeatures    []string      `json:"op_features"`
	Flags         []string      `json:"flags"`
	DataPool      string        `json:"data_pool"`
	Created       string        `json:"create_timestamp"`
	Accessed      string        `json:"access_timestamp"`
	Modified      string        `json:"modify_timestamp"`
	Parent        *RBDParent    `json:"parent"`
	Mirroring     *RBDMirroring `json:"mirroring"`
}

// FastDiff says whether `rbd du` of the image is cheap: fast-diff and object-map are on and neither map is flagged
// invalid. Otherwise du reads every object of the image.
func (i *RBDInfo) FastDiff() bool {
	return i != nil && slices.Contains(i.Features, "fast-diff") && slices.Contains(i.Features, "object-map") &&
		!slices.Contains(i.Flags, "object map invalid") && !slices.Contains(i.Flags, "fast diff invalid")
}

// RBDInfoOf builds `rbd info` of one image.
func RBDInfoOf(i ImageRef) (Command[*RBDInfo], error) {
	return imageCmd(CmdRBDInfo, decodeObject[RBDInfo], i)
}

// RBDSnapNamespace says what kind of snapshot an entry of `rbd snap ls --all` is: user, trash, group or mirror.
type RBDSnapNamespace struct {
	Type string `json:"type"`
}

// RBDSnap is one snapshot of `rbd snap ls --all`.
type RBDSnap struct {
	ID        uint64           `json:"id"`
	Name      string           `json:"name"`
	Size      uint64           `json:"size"`
	Protected string           `json:"protected"`
	Timestamp string           `json:"timestamp"`
	Namespace RBDSnapNamespace `json:"namespace"`
}

// RBDSnapLs builds `rbd snap ls --all` of one image.
func RBDSnapLs(i ImageRef) (Command[[]RBDSnap], error) {
	return imageCmd(CmdRBDSnapLs, decodeList[RBDSnap], i)
}

// RBDChild is one clone of `rbd children --all`.
type RBDChild struct {
	Pool      string `json:"pool"`
	Namespace string `json:"pool_namespace"`
	Image     string `json:"image"`
	ID        string `json:"id"`
	Trash     bool   `json:"trash"`
}

// RBDChildren builds `rbd children --all` of one image (the clones of all its snapshots, trashed ones included).
func RBDChildren(i ImageRef) (Command[[]RBDChild], error) {
	return imageCmd(CmdRBDChildren, decodeList[RBDChild], i)
}

// RBDWatcher is one client that has the image open. Address is sensitive.
type RBDWatcher struct {
	Address string `json:"address"`
	Client  uint64 `json:"client"`
	Cookie  uint64 `json:"cookie"`
}

// RBDStatus is `rbd status` of one image.
type RBDStatus struct {
	Watchers []RBDWatcher `json:"watchers"`
}

// RBDStatusOf builds `rbd status` of one image.
func RBDStatusOf(i ImageRef) (Command[*RBDStatus], error) {
	return imageCmd(CmdRBDStatus, decodeObject[RBDStatus], i)
}

// RBDTrash is one entry of `rbd trash ls --all --long`.
type RBDTrash struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Source      string `json:"source"`
	DeletedAt   string `json:"deleted_at"`
	Status      string `json:"status"`
	DefermentAt string `json:"deferment_end_time"`
}

// RBDTrashLs builds `rbd trash ls --all --long` of a pool and namespace.
func RBDTrashLs(p PoolRef) (Command[[]RBDTrash], error) {
	return poolCmd(CmdRBDTrashLs, decodeList[RBDTrash], p)
}

// RBDDuImage is one line of `rbd du`: the image or one of its snapshots.
type RBDDuImage struct {
	Name        string `json:"name"`
	Snapshot    string `json:"snapshot"`
	Provisioned uint64 `json:"provisioned_size"`
	Used        uint64 `json:"used_size"`
}

// RBDDu is `rbd du` of one image.
type RBDDu struct {
	Images           []RBDDuImage `json:"images"`
	TotalProvisioned uint64       `json:"total_provisioned_size"`
	TotalUsed        uint64       `json:"total_used_size"`
}

// RBDDuOf builds `rbd du` of one image, and only of one whose info shows that it is cheap (RBDInfo.FastDiff): without
// fast-diff, du reads every object of the image.
func RBDDuOf(i ImageRef, info *RBDInfo) (Command[*RBDDu], error) {
	if !info.FastDiff() {
		return Command[*RBDDu]{}, &Error{Command: CmdRBDDu, Kind: KindFailed, Detail: "the image has no valid fast-diff: du would read every object"}
	}
	return imageCmd(CmdRBDDu, decodeObject[RBDDu], i)
}

// RBDMirrorSummary is the summary of `rbd mirror pool status`.
type RBDMirrorSummary struct {
	Health       string         `json:"health"`
	DaemonHealth string         `json:"daemon_health"`
	ImageHealth  string         `json:"image_health"`
	States       map[string]int `json:"states"`
}

// RBDMirrorStatus is `rbd mirror pool status`.
type RBDMirrorStatus struct {
	Summary RBDMirrorSummary `json:"summary"`
}

// RBDMirrorPoolStatus builds `rbd mirror pool status` of a pool and namespace (the summary, no peer and no key).
func RBDMirrorPoolStatus(p PoolRef) (Command[*RBDMirrorStatus], error) {
	return poolCmd(CmdRBDMirrorPoolStatus, decodeObject[RBDMirrorStatus], p)
}
