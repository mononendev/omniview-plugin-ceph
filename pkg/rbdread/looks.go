package rbdread

import (
	"regexp"
	"strconv"
)

// What an image looks like, from its name only. These are guesses: any image can be given any name, and the plugin
// never reads a disk to check. The words "looks like" belong to whoever shows them.
const (
	LooksProxmoxVMDisk       = "proxmox-vm-disk"
	LooksProxmoxTemplateDisk = "proxmox-template-disk"
	LooksKubernetesCSI       = "kubernetes-csi"
)

var (
	// Proxmox VE names a disk of a guest vm-<vmid>-disk-<n> (also -cloudinit, and -state-<snapshot> for the RAM of a
	// snapshot), and the disk of a template base-<vmid>-disk-<n>. A vmid has three to nine digits.
	reProxmox = regexp.MustCompile(`^(vm|base)-([1-9][0-9]{2,8})-(?:disk-[0-9]+|cloudinit|state-[A-Za-z0-9_-]+)$`)
	// The Ceph CSI driver of Kubernetes names the image of a volume csi-vol-<uuid>; the image behind a volume snapshot
	// is csi-snap-<uuid>.
	reCSI = regexp.MustCompile(`^csi-(?:vol|snap)-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// LooksLike guesses what the image is from its name: one of the Looks constants and, for a Proxmox VE disk, the id of
// the guest in the name. It returns "" and 0 for any other name.
func LooksLike(name string) (kind string, guest int) {
	if m := reProxmox.FindStringSubmatch(name); m != nil {
		guest, _ = strconv.Atoi(m[2])
		if m[1] == "base" {
			return LooksProxmoxTemplateDisk, guest
		}
		return LooksProxmoxVMDisk, guest
	}
	if reCSI.MatchString(name) {
		return LooksKubernetesCSI, 0
	}
	return "", 0
}
