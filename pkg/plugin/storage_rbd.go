package plugin

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/rbdread"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The read actions of the block images. They read nothing until a person or an agent asks, and each ask is bounded by
// the reader (pkg/rbdread) and the pace of the connection (cephcmd.Pace): at most 30 rbd and radosgw-admin commands a
// minute together, one at a time, an opened image first; answers kept for 60 seconds.
const (
	actionStorageImages = "storage_images"
	actionStorageImage  = "storage_image"
)

func rbdActionDescriptors() []sdkaction.Descriptor {
	read := func(id, label, icon, description string, params *sdkaction.Schema, out reflect.Type) sdkaction.Descriptor {
		return sdkaction.Descriptor{
			ID: id, Label: label, Icon: icon, Scope: sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Idempotent: true,
			Description: description, ParamsSchema: params, OutputSchema: actionSchemaOf(out),
			Presentation: &sdkaction.Presentation{Palette: new(false), Agent: new(true)},
		}
	}
	return []sdkaction.Descriptor{
		read(actionStorageImages, "List block images", "hard-drive",
			"Lists the RBD images of the pools with the application rbd, a page at a time. It reads the names of a pool with one `rbd ls` and the header of an image only for the images on the page, a few at a time: when part of the page has no header yet, `pending` says how many and asking again reads more. Pass cursor (next_cursor of the page before) for the next page, and search for part of an id (pool/namespace/image). Snapshots, clones and watchers are not here: storage_image gives them. When pool is given the trash of that pool and its mirroring are read too. `part` says whether the answer is whole: off (no rbd user in the cluster file), denied (cephx refused), missing (rbd is not on the node), unsupported, partial (with the reason), none (no pool with rbd, or no image) or ok. `looks_like` is a guess from the name of the image only (a Proxmox VE disk, a Kubernetes volume): never a fact.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"again":     againParam,
					"pool":      {Type: sdkaction.SchemaString, Description: "Only this pool. Every pool with the application rbd when omitted.", MinLength: new(uint64(1))},
					"namespace": {Type: sdkaction.SchemaString, Description: "Only this RBD namespace of the pool; the empty string is the default namespace. The default and every named namespace when omitted."},
					"cursor":    {Type: sdkaction.SchemaString, Description: "The id after which the page starts: next_cursor of the page before."},
					"search":    {Type: sdkaction.SchemaString, Description: "Only the images whose id holds this text, in any case."},
				},
				AdditionalProperties: new(false),
			}, reflect.TypeFor[imagesOutput]()),
		read(actionStorageImage, "Block image", "hard-drive",
			"Shows one RBD image with its header, snapshots, clones and watchers. When fast-diff is on it gives the bytes the image uses; without it rbd would read every object, so the bytes are not measured and the answer says so. Addresses of the clients that have the image open are in the answer only with sensitive: true in the cluster file. Each part says why it is missing when it could not be read. `looks_like` is a guess from the name only, never a fact.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"again":     againParam,
					"pool":      {Type: sdkaction.SchemaString, Description: "The pool of the image.", MinLength: new(uint64(1))},
					"namespace": {Type: sdkaction.SchemaString, Description: "The RBD namespace of the image; the default namespace when omitted or empty."},
					"image":     {Type: sdkaction.SchemaString, Description: "The name of the image.", MinLength: new(uint64(1))},
				},
				Required:             []string{"pool", "image"},
				AdditionalProperties: new(false),
			}, reflect.TypeFor[imageOutput]()),
	}
}

// imagesOutput is the answer of storage-images: a page, and the state of the read.
type imagesOutput struct {
	Stamp
	FSID string `json:"fsid"`
	rbdread.Page
}

// imageOutput is the answer of storage-image.
type imageOutput struct {
	Stamp
	FSID string `json:"fsid"`
	rbdread.Opened
	// LooksLike is a sentence about what the name suggests, "" when it suggests nothing: a guess, never a fact.
	LooksLike string `json:"looks_like_note"`
	// Sensitive says whether the addresses of the watchers are in the answer.
	Sensitive bool `json:"sensitive"`
}

func (p *provider) runRBDAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, bool, error) {
	switch req.Action {
	case actionStorageImages:
		out, err := s.storageImages(ctx, req)
		return out, true, err
	case actionStorageImage:
		out, err := s.storageImage(ctx, req)
		return out, true, err
	}
	return resource.Value{}, false, nil
}

// rbdReader returns the reader of the connection, made on first use for the release the cluster runs.
func (s *session) rbdReader(snap *cluster.Snapshot) (*rbdread.Reader, error) {
	c, err := s.storage.readerOf(cephcmd.ProgramRBD, cephcmd.Release(snap.Release.Major), func(pace *cephcmd.Pace) io.Closer {
		var opts []rbdread.Option
		if storageClock.now != nil {
			opts = append(opts, rbdread.WithClock(storageClock.now))
		}
		return rbdread.New(s.runner, cephcmd.Release(snap.Release.Major), pace, opts...)
	})
	if err != nil {
		return nil, err
	}
	return c.(*rbdread.Reader), nil
}

func (s *session) storageImages(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	params, err := parameters(req.Input, "pool", "namespace", "cursor", "search")
	if err != nil {
		return resource.Value{}, err
	}
	q := rbdread.Query{}
	if q.Pool, err = textParam(params, "pool", false, maxNameBytes); err != nil {
		return resource.Value{}, err
	}
	if _, present := params["namespace"]; present {
		ns, err := textParam(params, "namespace", false, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		q.Namespace = &ns
	}
	if q.Cursor, err = textParam(params, "cursor", false, maxNameBytes*3); err != nil {
		return resource.Value{}, err
	}
	if q.Search, err = textParam(params, "search", false, maxNameBytes); err != nil {
		return resource.Value{}, err
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	out := imagesOutput{FSID: snap.FSID, Page: rbdread.Page{ImageList: storage.ImageList{Pools: []storage.PoolImages{}, Images: []storage.Image{}}}}
	if why := storageOff(s, cephcmd.ProgramRBD); why != "" {
		out.Part = storage.Part{State: storage.StateOff, Reason: why}
		return answer(out)
	}
	if !hasData(snap, cluster.PartOSDMap) {
		out.Part = storage.Part{State: storage.StateReading, Reason: "The pools of the cluster are not read yet, so the pools with the application rbd are not known."}
		return answer(out)
	}
	rd, err := s.rbdReader(snap)
	if err != nil {
		return resource.Value{}, err
	}
	out.Page = rd.Pools(ctx, snap.Pools, q)
	if err := ctx.Err(); err != nil {
		return resource.Value{}, err
	}
	for _, img := range out.Images {
		if e, err := imageEntry(snap.FSID, img); err == nil {
			s.storage.putOne(typeRBDImage, e)
		}
	}
	s.pruneImages(snap, rd)
	return answer(out)
}

func (s *session) storageImage(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	params, err := parameters(req.Input, "pool", "namespace", "image")
	if err != nil {
		return resource.Value{}, err
	}
	pool, err := textParam(params, "pool", true, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	ns, err := textParam(params, "namespace", false, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	name, err := textParam(params, "image", true, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	pref, err := cephcmd.NewPoolRef(pool, ns)
	if err != nil {
		return resource.Value{}, invalidInput("pool", "The pool or the namespace is not a name that the plugin puts in a command.")
	}
	ref, err := cephcmd.NewImageRef(pref, name)
	if err != nil {
		return resource.Value{}, invalidInput("image", "The image name is not one that the plugin puts in a command.")
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	if why := storageOff(s, cephcmd.ProgramRBD); why != "" {
		return resource.Value{}, &resource.ResourceOperationError{Code: "UNSUPPORTED", Title: "Off", Message: why}
	}
	if hasData(snap, cluster.PartOSDMap) && !rbdPool(snap, pool) {
		s.pruneImages(snap, nil)
		return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no pool named " + strconv.Quote(pool) + " with the application rbd."}
	}
	rd, err := s.rbdReader(snap)
	if err != nil {
		return resource.Value{}, err
	}
	opened, err := rd.Image(ctx, ref, s.spec.Sensitive)
	if err != nil {
		if ctx.Err() != nil {
			return resource.Value{}, ctx.Err()
		}
		if cephcmd.KindOf(err) == cephcmd.KindNotFound {
			s.storage.remove(typeRBDImage, string(imageID(ref.Pool, ref.Namespace, ref.Image)))
		}
		return resource.Value{}, rbdFailure(ref, err)
	}
	if e, err := imageEntry(snap.FSID, opened.Image); err == nil {
		s.storage.putOne(typeRBDImage, e)
	}
	return answer(imageOutput{FSID: snap.FSID, Opened: opened, LooksLike: looksLikeNote(opened.Image), Sensitive: s.spec.Sensitive})
}

// pruneImages drops from the store the images that are gone: those of a pool that no longer has the application rbd,
// and those that the reader knows to be deleted (rd may be nil).
func (s *session) pruneImages(snap *cluster.Snapshot, rd *rbdread.Reader) {
	ids := s.storage.ids(typeRBDImage)
	if len(ids) == 0 {
		return
	}
	var gone []string
	keep := make([]storage.ImageID, 0, len(ids))
	for _, id := range ids {
		pool, _, _ := strings.Cut(id, "/")
		if strings.HasPrefix(id, "unreadable:") {
			// The id of a name the plugin does not read holds no pool: the reader knows where it was listed, and
			// Gone says when a later list of that pool no longer names it.
			keep = append(keep, storage.ImageID(id))
			continue
		}
		if hasData(snap, cluster.PartOSDMap) && !rbdPool(snap, pool) {
			gone = append(gone, id)
		} else {
			keep = append(keep, storage.ImageID(id))
		}
	}
	if rd != nil {
		for _, id := range rd.Gone(keep) {
			gone = append(gone, string(id))
		}
	}
	s.storage.remove(typeRBDImage, gone...)
}

func rbdPool(snap *cluster.Snapshot, name string) bool {
	for _, p := range snap.Pools {
		if p.Name == name {
			for _, a := range p.Applications {
				if a == "rbd" {
					return true
				}
			}
		}
	}
	return false
}

// rbdFailure words the failure of reading one image. The words are fixed: what rbd printed can hold names.
func rbdFailure(ref cephcmd.ImageRef, err error) error {
	switch cephcmd.KindOf(err) {
	case cephcmd.KindNotFound:
		return &resource.ResourceOperationError{Err: err, Code: "NOT_FOUND", Title: "Not found", Message: "No image " + strconv.Quote(string(imageID(ref.Pool, ref.Namespace, ref.Image))) + " exists in this cluster (it may have been deleted or moved to the trash)."}
	case cephcmd.KindDenied:
		return &resource.ResourceOperationError{Err: err, Code: "FORBIDDEN", Title: "Not permitted", Message: "cephx refused the rbd user of this connection for pool " + strconv.Quote(ref.Pool) + ": the user does not exist, its key changed, or it lacks the read-only rbd profile on that pool."}
	case cephcmd.KindMissing:
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "No rbd", Message: "The rbd program is not on the node or in the toolbox that runs the commands of this connection."}
	case cephcmd.KindUnsupported:
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Not offered by this cluster", Message: "This release of Ceph does not know the rbd command that this answer needs."}
	case cephcmd.KindUnavailable, cephcmd.KindTransport:
		var ce *cephcmd.Error
		if errors.As(err, &ce) && ce.Kind == cephcmd.KindUnavailable && ce.Detail == rbdread.PaceBusy {
			return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Another command runs", Message: "Another storage command of this connection is still running (a read of the object gateway can take up to a minute), and the commands run one at a time. Ask again in a few seconds."}
		}
		if errors.As(err, &ce) && ce.Kind == cephcmd.KindUnavailable && ce.Detail == rbdread.PaceUsedUp {
			return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Too many commands", Message: "The plugin runs at most 30 rbd and radosgw-admin commands a minute on a connection, and they are in use. Ask again in a few seconds."}
		}
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "No answer", Message: "rbd did not answer: the monitors have no quorum, or the connection to the node is lost, or the command took too long."}
	}
	return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Could not be read", Message: "The image could not be read: rbd failed or printed output the plugin does not understand."}
}

// looksLikeNote says what the name of an image suggests, as a guess.
func looksLikeNote(img storage.Image) string {
	const guess = " This is a guess from the name of the image only: any image can have any name, and the plugin reads nothing inside it."
	switch img.LooksLike {
	case rbdread.LooksProxmoxVMDisk:
		return "Looks like a disk of Proxmox VE guest " + strconv.Itoa(img.Guest) + "." + guess
	case rbdread.LooksProxmoxTemplateDisk:
		return "Looks like a disk of Proxmox VE template " + strconv.Itoa(img.Guest) + "." + guess
	case rbdread.LooksKubernetesCSI:
		return "Looks like the image of a Kubernetes volume that the Ceph CSI driver made." + guess
	}
	return ""
}
