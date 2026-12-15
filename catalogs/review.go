package catalogs

import (
	"github.com/ieyoukan/mamela/provider/protocol"

	"github.com/ieyoukan/mamela-proxmox/proxmox"
)

// Review is what a person decided about one call (by its method and path, as the provider
// declares it), beyond what the API schema says. Every call that is not a GET has one: a call that
// changes something is never shipped without a person having looked at it.
type Review struct {
	// Handler is the name of the call's handler in Proxmox VE's API schema ("create_vm") this
	// review was made for: a schema where it is another fails the check (the call may do something
	// else now), and a person reviews the call again.
	Handler string
	// Effect classifies the call where no rule does (generate.go), or overrules one; Why says why.
	// It is never a read for a call that is not a GET.
	Effect protocol.Effect
	Why    string
	// Precondition, Measures, Values and Bind are the catalog entry's (protocol.Entry): the
	// parameter that carries the version a change is based on, the parameters that size what it
	// makes, the only values a parameter may have, and the parameters that must name the change's
	// object.
	Precondition string
	Measures     []protocol.Measure
	Values       map[string][]string
	Bind         []string
}

var (
	cpu    = protocol.Measure{Param: "cores", Name: protocol.MeasureCPU, Format: protocol.FormatCount}
	memory = protocol.Measure{Param: "memory", Name: protocol.MeasureMemoryMiB, Format: protocol.FormatCount}
)

// Reviewed is the reviewed table. Changing it is a reviewed change of the catalog: the generated
// pome/catalogs/proxmox.json shows what it changes.
var Reviewed = map[string]Review{
	"POST /nodes/{node}/storage/{storage}/upload": {Handler: "upload", Effect: protocol.EffectCreate,
		Why: "adds a file to a storage (an image to import, a cloud-init seed); Proxmox checks its checksum before it keeps it"},
	"POST /nodes/{node}/qemu": {Handler: "create_vm", Effect: protocol.EffectCreate,
		Why:      "allocates a VM and its disks",
		Measures: []protocol.Measure{cpu, memory, {Param: "scsi0", Name: protocol.MeasureDiskGiB, Format: protocol.FormatDrive}}},
	"PUT /nodes/{node}/qemu/{vmid}/config": {Handler: "update_vm", Effect: protocol.EffectChange,
		Why: "changes the configuration in place; only the parameters listed can be sent (vCPUs, memory, start at boot, the machine " +
			"type, PCI devices passed through by a resource mapping, tags, the description and the seed's CD-ROM): none removes, " +
			"detaches or replaces a disk (no scsiN but the seed's ide2; delete names only PCI devices, hostpci0..hostpci3). Proxmox " +
			"keeps new vCPUs, memory, machine type and PCI devices of a running VM pending until it next starts, unless its hotplug " +
			"applies them; only root may pass a device by its address or with a ROM file",
		Precondition: "digest", Measures: []protocol.Measure{cpu, memory}, Values: proxmox.ConfigValues()},
	"POST /nodes/{node}/qemu/{vmid}/template": {Handler: "template", Effect: protocol.EffectChange,
		Why: "converts a VM into a template in place: its disk becomes the read-only base of linked clones; no data is lost"},
	"POST /nodes/{node}/qemu/{template}/clone": {Handler: "clone_vm", Effect: protocol.EffectCreate,
		Why:    "makes a new VM (the change's newid) whose disk is a thin snapshot of the template's; only linked clones (full=0)",
		Values: map[string][]string{"full": {"0"}}, Bind: []string{"newid"}},
	"PUT /nodes/{node}/qemu/{vmid}/resize": {Handler: "resize_vm", Effect: protocol.EffectChange,
		Why: "grows a disk and keeps its data: Proxmox refuses a smaller size; only the disk scsi0 (disk=scsi0), never another " +
			"(a volume proxmox-csi attached, the cloud-init drive)",
		Precondition: "digest", Measures: []protocol.Measure{{Param: "size", Name: protocol.MeasureDiskGiB, Format: protocol.FormatSize}},
		Values: map[string][]string{"disk": {"scsi0"}}},
	"POST /nodes/{node}/qemu/{vmid}/status/start":    {Handler: "vm_start"},
	"POST /nodes/{node}/qemu/{vmid}/status/shutdown": {Handler: "vm_shutdown"},
	"POST /nodes/{node}/qemu/{vmid}/status/stop":     {Handler: "vm_stop"},
	"POST /nodes/{node}/qemu/{vmid}/status/reboot":   {Handler: "vm_reboot"},
	"POST /nodes/{node}/qemu/{vmid}/status/reset":    {Handler: "vm_reset"},
	// Deleting destroys the VM's disks (destroy-unreferenced-disks); purge, which also changes the
	// cluster's backup and replication jobs, is not declared.
	"DELETE /nodes/{node}/qemu/{vmid}": {Handler: "destroy_vm"},

	// Containers: adopted (made by hand), never created; deleted only by the explicit delete-lxc.
	"PUT /nodes/{node}/lxc/{vmid}/config": {Handler: "update_vm", Effect: protocol.EffectChange,
		Why: "changes a container's configuration in place; only the parameters listed can be sent (cores, memory, swap, start at boot, " +
			"tags and the description): none touches its root filesystem, mount points or network. Proxmox applies cores, memory and swap " +
			"to a running container at once, without restarting it (less memory than it uses makes its kernel reclaim memory, or stop " +
			"processes in it)",
		Precondition: "digest", Measures: []protocol.Measure{cpu, memory}, Values: map[string][]string{"onboot": {"0", "1"}}},
	"PUT /nodes/{node}/lxc/{vmid}/resize": {Handler: "resize_vm", Effect: protocol.EffectChange,
		Why: "grows a container's root filesystem in place and keeps its data (a running container keeps running): Proxmox refuses " +
			"a smaller size; only the root filesystem (disk=rootfs), never a mount point",
		Precondition: "digest", Measures: []protocol.Measure{{Param: "size", Name: protocol.MeasureDiskGiB, Format: protocol.FormatSize}},
		Values: map[string][]string{"disk": {"rootfs"}}},
	"POST /nodes/{node}/lxc/{vmid}/status/start": {Handler: "vm_start"},
	// A clean shutdown only: forceStop=1 (kill what does not stop in time) is never sent. Before
	// deleting, it waits (timeout) and fails the task when the container does not stop
	// (PVE/LXC.pm vm_stop: --nokill).
	"POST /nodes/{node}/lxc/{vmid}/status/shutdown": {Handler: "vm_shutdown", Values: map[string][]string{"forceStop": {"0"}}},
	"POST /nodes/{node}/lxc/{vmid}/status/stop":     {Handler: "vm_stop"},
	"POST /nodes/{node}/lxc/{vmid}/status/reboot":   {Handler: "vm_reboot"},
	// Deleting a container (delete-lxc, explicit, never planned). force (deleting a running
	// container) is not declared: Proxmox refuses to delete one that runs.
	"DELETE /nodes/{node}/lxc/{vmid}": {Handler: "destroy_vm", Effect: protocol.EffectLoseData,
		Why: "deletes a container and its volumes (destroy-unreferenced-disks: also the disks with its VMID that its configuration " +
			"does not name): their data is lost. purge also takes its VMID out of the cluster's backup jobs (a job that names only " +
			"it is deleted), replication jobs and HA resources; Proxmox removes its ACLs and firewall rules either way. Proxmox " +
			"refuses a running, protected or locked container",
		Values: map[string][]string{"purge": {"1"}, "destroy-unreferenced-disks": {"1"}}},
}
