package proxmox

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ieyoukan/mamela/provider/kit"
	"github.com/ieyoukan/mamela/provider/protocol"
)

// A VM (qemu) on Proxmox VE that exists already, made by a person or by another tool that no longer
// manages it, which Mamela manages once a person adopts it: the VM equivalent of a container
// (lxc.go). Mamela never creates, recreates, moves or deletes one, and never restarts one but when a
// person asks for it by name (reboot-vm, stop-vm).
//
//   - Declaring: the declaration names the VM by its VMID, inside the site's boundary (node, pool,
//     VMID range), or, named (Proxmox.named_vm), an existing VM outside the pool and the range, on
//     its node (any node of the cluster), that the operator names in the guard's settings too
//     ([[provider.proxmox.guard.named]], type "qemu"): it is adopted where it is, never moved into
//     the pool. Until a person adopts it, observe reports it as one to adopt (kit.Adopter), and the
//     plan shows what would change (previews) and changes nothing.
//   - Adopting (adopt-vm, explicit): one change of its configuration, based on the configuration
//     observed (its digest), appends this provider's marker line to its description and the site's
//     tag to its tags; what people wrote there stays. Nothing else changes, and it is not
//     restarted.
//   - Managing: only the values its declaration gives (cores, memory, start at boot, its machine
//     type, the PCI devices passed through to it by a resource mapping, the size of its boot disk
//     scsi0, running or stopped): the keys of the table of a VM's configuration (vmconfig.go). An
//     omitted value is never changed and makes no difference: its cloud-init drive,
//     its image, its other disks are never read into its state. Proxmox keeps new cores, memory,
//     machine type and PCI devices pending until the VM next starts (unless its hotplug applies
//     them at once): Mamela does not restart it, and its observation says what is pending (its
//     state, and its health: PVE-0601). The boot disk is grown, never shrunk.
//   - PCI devices: only by a resource mapping of the cluster that the guard's settings name
//     ([[provider.proxmox.guard.mappings]]); Proxmox lets only root pass a device by its address,
//     and Mamela never changes or removes one passed so. The declared list is the VM's hostpci0,
//     hostpci1, ... in its order; one the VM has beyond it is removed ("delete" names only those).
//   - Its other disks: Mamela grows scsi0 only (the catalog holds resize to disk=scsi0), and no
//     request it sends names another drive: scsi1 and above (the volumes proxmox-csi attaches and
//     detaches, vm-<id>-pvc-*), ide2 (cloud-init), virtio, sata. They are not part of what Mamela
//     observes, so their coming and going is never a difference. A change is based on the
//     configuration's digest, which their coming and going changes: Proxmox then refuses the change
//     (nothing is sent twice), and the next plan is based on the new digest.
//   - Ownership: a VM is Mamela's when it carries the marker line with its declared name (List), in
//     a pool (or, named, where its declaration names it). A VM Mamela made (ProxmoxVM: its marker
//     is the first lines of its description) is never one to adopt, nor is a container.
//   - Deleting: never. Removing its declaration keeps it (the kind has no removing operation: ADR
//     0013 of Mamela), and no operation deletes it: a person deletes it by hand.
//
// A VM is a node: mamelet can run on it once a person enrolls it (Mamela does not install it).

// KindExistingVM is the resource kind of an existing VM to adopt.
const KindExistingVM protocol.ResourceKind = "ProxmoxExistingVM"

// Operations of an existing VM (besides those it shares with ProxmoxVM: start-vm, shutdown-vm,
// grow-vm-disk, shrink-vm-disk, move-vm, adopt-vm, reboot-vm, stop-vm).
const (
	OpConfigureVM protocol.Op = "configure-vm" // the table's keys (and its tag): never a restart

	// Never carried out (the manifest says why); a difference is shown and denied.
	OpCreateExistingVM protocol.Op = "create-existing-vm"
	OpOtherDisks       protocol.Op = "change-vm-disks"
	OpUnmappedDevice   protocol.Op = "change-vm-device-by-address"
)

// What an existing VM's operations send of its configuration: only what each changes, the keys of
// the table (vmconfig.go). Never a drive (scsiN, ideN, virtioN, sataN); "delete" only of a
// removable key of the table (the catalog's values).
var setExistingVMConfig = protocol.Call{Method: "PUT", Path: setConfig.Path, Form: existingVMForm()}

// existingVMForm is the form of configure-vm: the table's keys, the tag, what "delete" removes, and
// the digest the change is based on.
func existingVMForm() []string {
	form := append(vmKeyNames(), "tags")
	if len(removableNames()) > 0 {
		form = append(form, "delete")
	}
	return append(form, "digest")
}

// The marker of an existing VM is one line of its description, appended to what people wrote there:
// "Managed by Mamela (proxmox provider): VM <name>. Do not edit this line."
const existingVMMarkerPrefix = "Managed by Mamela (proxmox provider): VM "

// ExistingVMMarker is the marker line of the existing VM declared with a name.
func ExistingVMMarker(name string) string { return existingVMMarkerPrefix + name + lxcMarkerSuffix }

// parseExistingVMMarker finds the existing VM's marker line, wherever it is in the description.
func parseExistingVMMarker(description string) (string, bool) {
	return parseLineMarker(existingVMMarkerPrefix, description)
}

// ExistingVMSpec is a declared existing VM: the site's boundary, the VMID of the VM to adopt, and
// the values Mamela manages. A value that is omitted is not managed: Mamela never changes it, and it
// makes no difference. Its JSON is what the Pome's Proxmox.named_vm writes.
type ExistingVMSpec struct {
	Bridge  string `json:"bridge,omitempty" doc:"existing primary NIC bridge of a named guest; preserve MAC, VLAN, firewall and IPv6"`
	IPv4    string `json:"ipv4,omitempty" doc:"primary IPv4, dhcp or host CIDR via gateway; a VM uses existing cloud-init ipconfig0"`
	Node    string `json:"node" doc:"the Proxmox VE node the VM is on"`
	Pool    string `json:"pool" doc:"the pool Mamela's token may change (the VM is in it, unless named)"`
	Tag     string `json:"tag" doc:"the tag Mamela adds to the VM's tags"`
	VMIDMin int64  `json:"vmidMin" doc:"the first VMID Mamela may use"`
	VMIDMax int64  `json:"vmidMax" doc:"the last VMID Mamela may use"`
	VMID    int64  `json:"vmid" doc:"the VMID of the existing VM to adopt (Mamela creates none of this kind)"`
	// Named: an existing VM outside the pool and the VMID range, on Node, that the operator names in
	// the guard's settings ([[provider.proxmox.guard.named]], type "qemu"); adopted where it is,
	// never moved into the pool. The guard blocks every change of one the settings do not name.
	Named bool `json:"named,omitzero" doc:"outside the pool and the VMIDs: a VM the guard's settings name ([[provider.proxmox.guard.named]]), adopted where it is"`
	// The managed values: nil when not managed.
	Cores     *int64 `json:"cores,omitzero" doc:"its cores per socket (not managed when omitted; Proxmox applies a change when it next starts)"`
	MemoryMib *int64 `json:"memoryMib,omitzero" doc:"its memory in MiB (not managed when omitted; Proxmox applies a change when it next starts)"`
	DiskGib   *int64 `json:"diskGib,omitzero" doc:"its boot disk scsi0 in GiB, only ever grown (not managed when omitted); no other disk is ever touched"`
	Onboot    *bool  `json:"onboot,omitzero" doc:"start it when the node boots (not managed when omitted)"`
	// Machine and Hostpci are keys of the table (vmconfig.go) Proxmox applies when the VM next
	// starts. Hostpci is the whole list, in an object: none (omitted) manages none of its devices,
	// and an empty list removes them all (Mamela's generated Pome omits an empty list that is a
	// field of its own). Machine has no values tag: Emela has no variant Q35 (an upper-case name with a
	// lower-case letter), which Mamela's generator would make of q35; the Pome's Machine names them,
	// and existingVMSpec checks it.
	Machine string       `json:"machine,omitempty" doc:"its machine type, q35 (needed to pass a device as PCI Express) or i440fx (not managed when omitted; Proxmox applies a change when it next starts)"`
	Hostpci *HostpciList `json:"hostpci,omitzero" doc:"the PCI devices passed through to it (not managed when omitted; Proxmox applies a change when it next starts)"`
	// Power has no values tag: an enum would repeat ProxmoxLxc's variants (Running, Stopped) in
	// Proxmox.Kinds, where Emela's variants of one module clash. existingVMSpec checks it.
	Power string `json:"power,omitempty" doc:"keep it \"running\" or \"stopped\" (not managed when omitted)"`
}

func existingVMSpec(v jsontext.Value) (ExistingVMSpec, error) {
	var s ExistingVMSpec
	if err := json.Unmarshal(v, &s, json.RejectUnknownMembers(true)); err != nil {
		return s, err
	}
	switch {
	case s.Node == "" || s.Pool == "" || s.Tag == "":
		return s, errors.New("node, pool and tag are required")
	case s.VMIDMin < 100 || s.VMIDMax < s.VMIDMin || s.VMIDMax > 999999999:
		return s, fmt.Errorf("VMID range %d..%d is not a Proxmox VMID range", s.VMIDMin, s.VMIDMax)
	case s.Named && s.inRange(s.VMID):
		return s, fmt.Errorf("vmid %d is in the declared VMIDs %d..%d: a VM there is inside the boundary by its pool; declare it "+
			"in pool %s, not named", s.VMID, s.VMIDMin, s.VMIDMax, s.Pool)
	case s.Named && (s.VMID < 100 || s.VMID > 999999999):
		return s, fmt.Errorf("vmid %d is not a Proxmox VMID", s.VMID)
	case !s.Named && !s.inRange(s.VMID):
		return s, fmt.Errorf("vmid %d is outside the declared VMIDs %d..%d: Mamela adopts only a VM inside its boundary; to adopt it "+
			"where it is, name it in [provider.proxmox.guard] ([[provider.proxmox.guard.named]], type \"qemu\") and declare it with "+
			"Proxmox.named_vm", s.VMID, s.VMIDMin, s.VMIDMax)
	case s.Cores != nil && *s.Cores < 1:
		return s, errors.New("cores must be 1 or more")
	case s.MemoryMib != nil && *s.MemoryMib < 16:
		return s, errors.New("memoryMib must be 16 or more (Proxmox's least)")
	case s.DiskGib != nil && *s.DiskGib < 1:
		return s, errors.New("diskGib must be 1 or more")
	case s.Power != "" && s.Power != "running" && s.Power != "stopped":
		return s, fmt.Errorf("power %q is not running or stopped", s.Power)
	case s.Machine != "" && s.Machine != MachineQ35 && s.Machine != MachineI440fx:
		return s, fmt.Errorf("machine %q is not %s or %s", s.Machine, MachineQ35, MachineI440fx)
	}
	if s.Hostpci != nil {
		devices := s.Hostpci.Devices
		if len(devices) > maxHostPCI {
			return s, fmt.Errorf("hostpci has %d devices: Mamela manages at most %d (hostpci0..hostpci%d)", len(devices), maxHostPCI, maxHostPCI-1)
		}
		seen := map[string]bool{}
		for i, d := range devices {
			switch {
			case !mappingIDRe.MatchString(d.Mapping):
				return s, fmt.Errorf("hostpci %d: mapping %q is not the id of a resource mapping (a letter, then letters, digits, _ and -)", i, d.Mapping)
			case seen[d.Mapping]:
				return s, fmt.Errorf("hostpci %d: mapping %s is passed through twice", i, d.Mapping)
			case d.PCIe && s.Machine == MachineI440fx:
				return s, fmt.Errorf("hostpci %d: a PCI Express device (pcie) needs machine q35, and the declaration says i440fx", i)
			}
			seen[d.Mapping] = true
		}
	}
	return s, validNetwork(s.Named, s.Bridge, s.IPv4)
}

func (s ExistingVMSpec) inRange(vmid int64) bool { return vmid >= s.VMIDMin && vmid <= s.VMIDMax }

// misplaced says how a VM (its observed IDs, the pool it is in) is not where its declaration puts it
// ("" when it is), apart from its VMID: on the node, in the pool and in the range; or, named, on the
// node and out of the pool (where the pool's grants would reach it beyond what its name gives).
func (s ExistingVMSpec) misplaced(id map[string]string, observedPool string) string {
	if !s.Named {
		return movedFrom(s.Node, s.Pool, s.VMIDMin, s.VMIDMax, id, observedPool)
	}
	var out []string
	if id["node"] != s.Node {
		out = append(out, fmt.Sprintf("it is on node %s, named on %s", id["node"], s.Node))
	}
	if observedPool == s.Pool {
		out = append(out, fmt.Sprintf("it is in pool %s with a VMID outside %d..%d: a named VM stays out of the pool", s.Pool, s.VMIDMin, s.VMIDMax))
	}
	return strings.Join(out, "; ")
}

// ExistingVMState is what is observed of an existing VM: what its declaration may manage, and
// nothing else (not its other disks or the contents of its cloud-init drive).
type ExistingVMState struct {
	Net0      string `json:"net0,omitempty"`
	IPConfig0 string `json:"ipconfig0,omitempty"`
	Cores     int64  `json:"cores,omitzero"`
	Sockets   int64  `json:"sockets,omitzero"`
	MemoryMiB int64  `json:"memoryMiB,omitzero"`
	// DiskGiB and DiskStorage are its boot disk's (scsi0): 0 and "" when it has none.
	DiskGiB     int64  `json:"diskGiB,omitzero"`
	DiskStorage string `json:"diskStorage,omitempty"`
	Onboot      bool   `json:"onboot,omitzero"`
	// Machine is its machine type as written ("" when it has none); Hostpci its PCI devices
	// passed through, by key (hostpci0: "mapping=gpu,pcie=1").
	Machine string            `json:"machine,omitempty"`
	Hostpci map[string]string `json:"hostpci,omitempty"`
	// Pending are the keys of the table Proxmox applies when the VM next starts (GET .../pending),
	// for a VM that is Mamela's: what a restart (reboot-vm) brings.
	Pending []string `json:"pending,omitempty"`
	Running bool     `json:"running,omitzero"`
	Pool    string   `json:"pool,omitempty"`
	Tags    []string `json:"tags,omitempty"`
	Tagged  bool     `json:"tagged,omitzero"` // it has the declared tag
	// Description is, for a VM to adopt only, its description: adopting it appends the marker to it.
	Description string `json:"description,omitempty"`
	// Missing is, for a declared VM that is not there to adopt, what is at its VMID.
	Missing string `json:"missing,omitempty"`
	// Uptime is what List read, for the observed node; it is not reported in the state.
	Uptime int64 `json:"uptime,omitzero"`
}

// existingVMKind is the kind ProxmoxExistingVM.
type existingVMKind struct{ run *run }

func (*existingVMKind) Kind() protocol.ResourceKind { return KindExistingVM }
func (*existingVMKind) IsNode() bool                { return true }
func (*existingVMKind) Spec() any                   { return ExistingVMSpec{} }
func (*existingVMKind) Reads() []protocol.Call      { return append(slices.Clone(reads), getPending) }

func (*existingVMKind) Doc() string {
	return "A virtual machine on Proxmox VE that exists already (made by a person, or by a tool that no longer manages it), which\n" +
		"Mamela manages once adopted (adopt-vm): only the values declared; an omitted value is never changed. Mamela never\n" +
		"creates, recreates, moves or deletes one, never restarts one unless a person asks (reboot-vm, stop-vm), grows only its\n" +
		"boot disk scsi0 and never touches another disk (proxmox-csi's volumes, the cloud-init drive).\n" +
		"One outside the pool and the VMIDs is declared named, on its node, and named in the guard's settings too."
}

func (*existingVMKind) Operations() []protocol.Operation {
	return []protocol.Operation{
		// configure-vm stays for a VM that manages nothing: it puts back a tag a person removed. Its
		// cores and memory are changed only when declared.
		// Each key's privileges come from the table (vmconfig.go), used only when it is declared.
		kit.Op(OpConfigureVM, configureVMNeeds(), setExistingVMConfig),
		reachedIf(kit.Op(OpGrow, needs(atGuest("VM.Config.Disk"), atStorage("diskStorage", "Datastore.AllocateSpace")), resizeDisk), declares("diskGib")),
		reachedIf(kit.Op(OpStart, atGuest("VM.PowerMgmt"), startVM), says("power", "running")),
		reachedIf(kit.Op(OpShutdown, atGuest("VM.PowerMgmt"), shutdownVM), says("power", "stopped")),
		kit.Unsupported(opUnsafeNetwork, networkHint),
		kit.Unsupported(OpShrink, "shrinking a disk can destroy data"),
		kit.Unsupported(OpMove, "Mamela never moves a VM to another node, pool or VMID: migrate it by hand (qm migrate) and declare where it is, "+
			"or declare it where it is"),
		kit.Unsupported(OpCreateExistingVM, "Mamela does not create a VM it is to adopt: it adopts one that exists (declare its VMID, then adopt-vm); "+
			"a VM Mamela makes is a ProxmoxVM"),
		kit.Unsupported(OpOtherDisks, "Mamela grows only a VM's boot disk scsi0, and never attaches, detaches or resizes any other disk "+
			"(scsi1 and above, such as proxmox-csi's volumes, ide2, virtio, sata)"),
		kit.Unsupported(OpUnmappedDevice, "Proxmox lets only root pass a PCI device by its address, or change or remove one passed so: Mamela "+
			"passes devices only by a resource mapping of the cluster (hostpci0..hostpci3); map the device and replace it by hand"),
		kit.ExplicitOp(OpReboot, atGuest("VM.PowerMgmt"), rebootVM),
		kit.ExplicitOp(OpStop, atGuest("VM.PowerMgmt"), stopVM),
		kit.AdoptOp(OpAdopt, atGuest("VM.Config.Options"), setMarker),
	}
}

// List is every VM in a pool, or named by a declaration of the observation where it is (its node
// and VMID), that carries this provider's existing VM marker. A template is never one.
func (k *existingVMKind) List(c *kit.Client) ([]kit.Object, error) {
	rd := k.run.reader(c)
	vms, err := rd.list()
	if err != nil {
		return nil, err
	}
	var out []kit.Object
	for _, vmid := range slices.Sorted(maps.Keys(vms)) {
		g := vms[vmid]
		if g.Pool == "" && k.run.namedVMs[vmid] != g.Node || g.Template == 1 {
			continue
		}
		cfg, err := rd.config(g.Node, vmid)
		if err != nil {
			return nil, err
		}
		if name, ok := parseExistingVMMarker(cfg.Description); ok && !cfg.Template {
			x := existingVMObject(g, cfg, name)
			var pending []pendingEntry
			if err := get(c, getPending, ids(g.Node, vmid), nil, &pending); err != nil {
				return nil, err
			}
			st := x.State.(ExistingVMState)
			st.Pending = pendingKeys(pending)
			x.State = st
			out = append(out, x)
		}
	}
	return out, nil
}

func existingVMObject(g resource, cfg vmConfig, name string) kit.Object {
	running := g.Status == "running"
	memory := cfg.Memory
	if !cfg.HasMemory {
		memory = 512 // Proxmox's default
	}
	st := ExistingVMState{Net0: cfg.Net0, IPConfig0: cfg.IPConfig0, Cores: cfg.Cores, Sockets: cfg.Sockets, MemoryMiB: memory, Onboot: cfg.Onboot, Running: running, Pool: g.Pool,
		Tags: cfg.Tags, Machine: cfg.Machine}
	for i, v := range cfg.HostPCI {
		if st.Hostpci == nil {
			st.Hostpci = map[string]string{}
		}
		st.Hostpci["hostpci"+strconv.Itoa(i)] = v
	}
	if !strings.Contains(cfg.SCSI0, "media=cdrom") {
		st.DiskGiB, st.DiskStorage = cfg.DiskGiB, diskStorage(cfg.SCSI0)
	}
	if running {
		st.Uptime = g.Uptime
	}
	return kit.Object{Name: name, IDs: ids(g.Node, g.VMID), Version: cfg.Digest, State: st}
}

// Adopts implements kit.Adopter: a declaration names the VM it adopts by its VMID, on its node.
func (*existingVMKind) Adopts(r protocol.Resource) (map[string]string, error) {
	s, err := existingVMSpec(r.Spec)
	if err != nil {
		return nil, err
	}
	return ids(s.Node, s.VMID), nil
}

// Find implements kit.Finder: the VM with the VMID on the node, if it is a VM (qemu, not a template)
// that carries no mark of Mamela's. Whether it is inside the declared boundary is the declaration's
// (claim).
func (k *existingVMKind) Find(c *kit.Client, id map[string]string) (*kit.Object, error) {
	vmid, err := strconv.ParseInt(id["vmid"], 10, 64)
	if err != nil || id["node"] == "" {
		return nil, nil
	}
	rd := k.run.reader(c)
	vms, err := rd.list()
	if err != nil {
		return nil, err
	}
	g, ok := vms[vmid]
	if !ok || g.Node != id["node"] || g.Template == 1 {
		return nil, nil
	}
	cfg, err := rd.config(g.Node, vmid)
	if err != nil || anyMark(cfg.Description) || cfg.Template {
		return nil, err
	}
	x := existingVMObject(g, cfg, g.Name)
	st := x.State.(ExistingVMState)
	st.Description = cfg.Description
	x.State, x.Adoptable = st, true
	return &x, nil
}

// claim makes what kit observed of an existing VM what Mamela is told: a node with its state, owned
// with its marker (tagged or not: a missing tag is put back), or adoptable only inside the declared
// boundary (node, pool, VMID range, the declared VMID; named: node, out of the pool, the declared
// VMID).
func (k *existingVMKind) claim(o *protocol.Observed, r *protocol.Resource) error {
	if !o.Exists {
		return nil
	}
	var st ExistingVMState
	if err := decodeState(*o, &st); err != nil {
		return err
	}
	vmid, _ := strconv.ParseInt(o.IDs["vmid"], 10, 64)
	o.Node = &protocol.ObservedNode{ID: vmid, Running: st.Running}
	if st.Running {
		o.Node.UptimeSeconds = st.Uptime
	}
	st.Uptime = 0
	if r != nil {
		s, err := existingVMSpec(r.Spec)
		if err != nil {
			return err
		}
		switch {
		case o.Adoptable:
			o.Node = nil
			if s.misplaced(o.IDs, st.Pool) != "" || vmid != s.VMID || anyMark(st.Description) {
				// Outside the declared boundary: never Mamela's to take over.
				o.Adoptable, st.Description = false, ""
			}
		default:
			st.Tagged = slices.Contains(st.Tags, s.Tag)
		}
	}
	o.State = encode(st)
	return nil
}

// Missing says what is at a declared VM's VMID when there is no VM to adopt there: Mamela does not
// create one, and the plan says why.
func (k *existingVMKind) Missing(c *kit.Client, r protocol.Resource) (any, error) {
	s, err := existingVMSpec(r.Spec)
	if err != nil {
		return nil, err
	}
	rd := k.run.reader(c)
	gs, err := rd.guests()
	if err != nil {
		return nil, err
	}
	g, ok := gs[s.VMID]
	why := ""
	switch {
	case !ok && s.Named:
		why = fmt.Sprintf("no VM has VMID %d among the guests Mamela's token sees: a named VM is seen once [provider.proxmox.guard] "+
			"names it ([[provider.proxmox.guard.named]]: node %q, vmid %d, type \"qemu\") and the bootstrap script has run again (it grants "+
			"VM.Audit on /vms/%d)", s.VMID, s.Node, s.VMID, s.VMID)
	case !ok:
		why = fmt.Sprintf("no VM has VMID %d (among the guests Mamela's token sees: those of pool %s)", s.VMID, s.Pool)
	case g.Type != "qemu":
		why = fmt.Sprintf("VMID %d is a container (lxc), not a VM: declare it as a ProxmoxLXC (Proxmox.lxc, or Proxmox.named_lxc)", s.VMID)
	case g.Node != s.Node && s.Named:
		why = fmt.Sprintf("VM %d is on node %s, and the declaration names it on %s (was it migrated?): declare and name it where it is, "+
			"in the declaration and in [provider.proxmox.guard] (Mamela never moves a VM)", s.VMID, g.Node, s.Node)
	case g.Node != s.Node:
		why = fmt.Sprintf("VM %d is on node %s, and the declaration puts it on %s: declare it where it is (Mamela never moves a VM)",
			s.VMID, g.Node, s.Node)
	case g.Template == 1:
		why = fmt.Sprintf("VM %d is a template, not a VM that runs", s.VMID)
	default:
		cfg, err := rd.config(g.Node, s.VMID)
		if err != nil {
			return nil, err
		}
		switch name, ok := parseExistingVMMarker(cfg.Description); {
		case ok && name != r.Name:
			why = fmt.Sprintf("VM %d is Mamela's already, for %s %s (its marker): a VM is one declaration's; remove one of the two "+
				"declarations", s.VMID, KindExistingVM, name)
		case ok:
			why = fmt.Sprintf("VM %d carries this declaration's marker, and it is in no pool (pool %q): put it back in pool %s",
				s.VMID, g.Pool, s.Pool)
		case anyMark(cfg.Description):
			why = fmt.Sprintf("VM %d carries a mark of Mamela's that is not an existing VM's marker (in its description): it is "+
				"Mamela's already (a ProxmoxVM: declare it as one), or was; remove that line by hand if Mamela never managed it", s.VMID)
		case cfg.Template:
			why = fmt.Sprintf("VM %d is a template, not a VM that runs", s.VMID)
		default:
			why = fmt.Sprintf("VM %d is not one to adopt", s.VMID)
		}
	}
	return ExistingVMState{Missing: why}, nil
}

// Diff implements kit.Kind: the changes of an existing VM Mamela has, and the same changes, as
// previews, for one to adopt (except the tag, which adopting writes).
func (k *existingVMKind) Diff(d kit.Desired) ([]protocol.Change, error) {
	r, o := d.Resource, d.Observed
	s, err := existingVMSpec(r.Spec)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.ID, err)
	}
	var st ExistingVMState
	if err := decodeState(o, &st); err != nil {
		return nil, err
	}
	switch {
	case !o.Exists:
		why := st.Missing
		if why == "" {
			why = fmt.Sprintf("no VM with VMID %d is there to adopt", s.VMID)
		}
		return []protocol.Change{{Resource: r.ID, Kind: KindExistingVM, Op: OpCreateExistingVM,
			Reasons: []string{why + "; Mamela does not create it: it adopts a VM that exists (adopt-vm)"}}}, nil
	case o.Adoptable:
		return existingVMChanges(r, s, o, st, true), nil
	case !o.Owned && !o.Unfinished:
		return nil, nil // not Mamela's: nothing is planned for it
	}
	return existingVMChanges(r, s, o, st, false), nil
}

// existingVMChanges are the changes that make an existing VM what its declaration says: one change
// of its configuration at a time (each needs the version it was planned on: the boot disk first,
// then the rest), and its power, late. None restarts it. A preview (a VM to adopt) has every change
// of its configuration, and not its tag.
func existingVMChanges(r protocol.Resource, s ExistingVMSpec, o protocol.Observed, st ExistingVMState, preview bool) []protocol.Change {
	id := map[string]string{"node": o.IDs["node"], "vmid": o.IDs["vmid"]}
	var out []protocol.Change
	unsupported := func(op protocol.Op, why string) {
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindExistingVM, Op: op, IDs: id, Reasons: []string{why}})
	}
	moved := s.misplaced(id, st.Pool)
	if want := strconv.FormatInt(s.VMID, 10); id["vmid"] != want {
		moved = strings.Join(slices.DeleteFunc([]string{moved, fmt.Sprintf("its VMID %s is not the declared %s", id["vmid"], want)},
			func(x string) bool { return x == "" }), "; ")
	}
	if moved != "" {
		unsupported(OpMove, moved)
		return out
	}

	params, netErr := networkParams(true, st.Net0, st.IPConfig0, s.Bridge, s.IPv4)
	if netErr != nil {
		unsupported(opUnsafeNetwork, netErr.Error())
		return out
	}
	var why []string
	if len(params) > 0 {
		why = append(why, networkReason(true))
	}
	sized := false
	if s.Cores != nil && *s.Cores != st.Cores {
		params["cores"] = []string{strconv.FormatInt(*s.Cores, 10)}
		w := fmt.Sprintf("cores %d -> %d", st.Cores, *s.Cores)
		if st.Sockets > 1 {
			w += fmt.Sprintf(" (of each of its %d sockets: %d -> %d vCPUs)", st.Sockets, st.Sockets*st.Cores, st.Sockets**s.Cores)
		}
		why, sized = append(why, w), true
	}
	if s.MemoryMib != nil && *s.MemoryMib != st.MemoryMiB {
		params["memory"] = []string{strconv.FormatInt(*s.MemoryMib, 10)}
		why, sized = append(why, fmt.Sprintf("memory %d -> %d MiB", st.MemoryMiB, *s.MemoryMib)), true
	}
	if s.Onboot != nil && *s.Onboot != st.Onboot {
		params["onboot"] = []string{boolText(*s.Onboot)}
		why = append(why, fmt.Sprintf("start at boot %s -> %s", onOff(st.Onboot), onOff(*s.Onboot)))
	}
	var later []string // what Proxmox applies when the VM next starts
	if sized {
		later = append(later, "cores and memory")
	}
	if s.Machine != "" && machineType(st.Machine) != s.Machine {
		params["machine"] = []string{machineValue(s.Machine)}
		from := machineType(st.Machine)
		if from == "" || st.Machine != "" && st.Machine != machineValue(from) {
			from = fmt.Sprintf("%q", st.Machine)
		}
		why, later = append(why, fmt.Sprintf("machine %s -> %s", from, s.Machine)), append(later, "machine type")
	}
	if s.Hostpci != nil {
		set, del, w, blocked := hostpciChanges(s.Hostpci.Devices, st.Hostpci)
		switch {
		case blocked != "":
			unsupported(OpUnmappedDevice, blocked)
		case len(set) > 0 || len(del) > 0:
			for k, v := range set {
				params[k] = []string{v}
			}
			if len(del) > 0 {
				params["delete"] = []string{strings.Join(del, ",")}
			}
			why, later = append(why, w...), append(later, "PCI devices")
		}
	}
	if !preview && !st.Tagged {
		tags := withTag(st.Tags, s.Tag)
		params["tags"] = []string{strings.Join(tags, ";")}
		why = append(why, fmt.Sprintf("tag it %s again (its tags %v are kept)", s.Tag, st.Tags))
	}
	var configure, grow *protocol.Change
	if len(params) > 0 {
		params["digest"] = []string{o.Version}
		if len(later) > 0 && st.Running {
			why = append(why, fmt.Sprintf("Mamela does not restart it: Proxmox keeps the new %s pending until the VM next starts "+
				"(unless its hotplug applies them at once), and its observation says so (pending, PVE-0601); restart it when it suits "+
				"(mamela act reboot-vm)", strings.Join(later, ", ")))
		}
		configure = &protocol.Change{Resource: r.ID, Kind: KindExistingVM, Op: OpConfigureVM, IDs: id, Precondition: o.Version, Reasons: why,
			Requests: []protocol.Approved{req(setExistingVMConfig, params)}}
	}
	switch {
	case s.DiskGib == nil:
	case st.DiskGiB == 0:
		unsupported(OpOtherDisks, fmt.Sprintf("it has no disk scsi0 to grow to %d GiB: remove diskGib from its declaration", *s.DiskGib))
	case *s.DiskGib > st.DiskGiB:
		reasons := []string{fmt.Sprintf("boot disk scsi0 %d -> %d GiB, grown in place (a running VM keeps running; grow its partition "+
			"and file system inside it); no other disk is touched", st.DiskGiB, *s.DiskGib)}
		if configure != nil && !preview {
			var next []string
			for _, w := range configure.Reasons {
				if !strings.HasPrefix(w, "Mamela does not restart") {
					next = append(next, w)
				}
			}
			reasons = append(reasons, "then, in the next plan (each change is based on the configuration it was planned on): "+strings.Join(next, "; "))
		}
		grow = &protocol.Change{Resource: r.ID, Kind: KindExistingVM, Op: OpGrow, IDs: id, Precondition: o.Version, Reasons: reasons,
			Requests: []protocol.Approved{req(resizeDisk, map[string][]string{"disk": {"scsi0"}, "size": {fmt.Sprintf("%dG", *s.DiskGib)},
				"digest": {o.Version}})}}
	}
	switch {
	case preview:
		for _, c := range []*protocol.Change{grow, configure} {
			if c != nil {
				out = append(out, *c)
			}
		}
	case grow != nil:
		out = append(out, *grow)
	case configure != nil:
		out = append(out, *configure)
	}
	switch {
	// Do not boot on the old network when growth deferred the edit.
	// Re-observe even a successful network change before starting.
	case s.Power == "running" && !st.Running && (preview || !touchesNetwork(params)):
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindExistingVM, Op: OpStart, IDs: id, Late: true,
			Requests: []protocol.Approved{req(startVM, nil)}, Reasons: []string{"start it, as declared (running)"}})
	case s.Power == "stopped" && st.Running:
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindExistingVM, Op: OpShutdown, IDs: id, Late: true,
			Requests: []protocol.Approved{req(shutdownVM, nil)},
			Reasons:  []string{"shut it down, as declared (stopped): its guest is asked to power off; one that does not is stopped by hand (stop-vm)"}})
	}
	if s.DiskGib != nil && st.DiskGiB > 0 && *s.DiskGib < st.DiskGiB {
		unsupported(OpShrink, fmt.Sprintf("boot disk scsi0 %d -> %d GiB", st.DiskGiB, *s.DiskGib))
	}
	return out
}

// Prepare implements kit.Explicit: adopt-vm, reboot-vm and stop-vm, from what was observed.
func (*existingVMKind) Prepare(op protocol.Op, o protocol.Observed, desired *protocol.Resource) (protocol.Change, error) {
	var st ExistingVMState
	if err := decodeState(o, &st); err != nil {
		return protocol.Change{}, err
	}
	vmid := o.IDs["vmid"]
	c := protocol.Change{Resource: o.ID, Kind: o.Kind, Op: op, IDs: map[string]string{"node": o.IDs["node"], "vmid": vmid}}
	switch op {
	case OpAdopt:
		return prepareAdoptExistingVM(c, o, st, desired)
	case OpReboot, OpStop:
		switch {
		case !o.Owned:
			return protocol.Change{}, fmt.Errorf("%s: VM %s is not Mamela's (adopt it first: adopt-vm); nothing was done", o.ID, vmid)
		case !st.Running && op == OpReboot:
			return protocol.Change{}, fmt.Errorf("%s: VM %s is stopped; nothing to restart (declare it running, or start it by hand)", o.ID, vmid)
		case !st.Running:
			return protocol.Change{}, fmt.Errorf("%s: VM %s is stopped already", o.ID, vmid)
		}
		if op == OpReboot {
			c.Requests = []protocol.Approved{req(rebootVM, nil)}
			pending := "what is pending of its configuration takes effect (none is now)"
			if len(st.Pending) > 0 {
				pending = "its pending configuration takes effect: " + strings.Join(st.Pending, ", ")
			}
			c.Reasons = []string{fmt.Sprintf("ask the guest of VM %s (%s) to restart (ACPI): what runs in it stops and starts again; %s",
				vmid, o.Name, pending)}
		} else {
			c.Requests = []protocol.Approved{req(stopVM, nil)}
			c.Reasons = []string{fmt.Sprintf("stop VM %s (%s) at once (as pulling its power: what its guest did not save is lost); "+
				"a VM declared running is started again by the next plan (declare it stopped to keep it so)", vmid, o.Name)}
		}
		return c, nil
	}
	return protocol.Change{}, fmt.Errorf("%s is not an explicit operation of an existing VM (it has %s, %s, %s; Mamela never deletes one)",
		op, OpAdopt, OpReboot, OpStop)
}

// prepareAdoptExistingVM is the change that takes over an existing VM: append this provider's
// marker line to its description and the tag to its tags, based on the configuration observed (its
// digest). Nothing else of it changes, and it is not restarted. It is refused, with nothing sent,
// for a VM outside the declared boundary or one that carries a mark of Mamela's.
func prepareAdoptExistingVM(c protocol.Change, o protocol.Observed, st ExistingVMState, desired *protocol.Resource) (protocol.Change, error) {
	vmid := o.IDs["vmid"]
	if !o.Adoptable || desired == nil {
		return protocol.Change{}, fmt.Errorf("%s: only a declared VM observed as one to adopt (its VMID declared, inside the boundary, "+
			"without a mark of Mamela's) can be adopted; VM %s is not; nothing was done", o.ID, vmid)
	}
	s, err := existingVMSpec(desired.Spec)
	if err != nil {
		return protocol.Change{}, fmt.Errorf("%s: %w", o.ID, err)
	}
	var refuse []string
	if moved := s.misplaced(o.IDs, st.Pool); moved != "" {
		refuse = append(refuse, moved+" (Mamela takes over only what is inside its boundary)")
	}
	if vmid != strconv.FormatInt(s.VMID, 10) {
		refuse = append(refuse, fmt.Sprintf("its VMID is not the declared %d", s.VMID))
	}
	if anyMark(st.Description) {
		refuse = append(refuse, "its description carries a mark of Mamela's: it is Mamela's already (another declaration's), or was")
	}
	if name, ok := parseExistingVMMarker(ExistingVMMarker(o.Name)); !ok || name != o.Name {
		refuse = append(refuse, fmt.Sprintf("its name %q cannot be written into the marker", o.Name))
	}
	description := withLine(st.Description, ExistingVMMarker(o.Name))
	if len(description) > maxDescription {
		refuse = append(refuse, fmt.Sprintf("its description would be %d bytes with the marker, and Proxmox keeps at most %d: shorten it first",
			len(description), maxDescription))
	}
	if len(refuse) > 0 {
		return protocol.Change{}, fmt.Errorf("%s: VM %s cannot be adopted: %s; nothing was done", o.ID, vmid, strings.Join(refuse, "; "))
	}
	tags := withTag(st.Tags, s.Tag)
	c.Precondition = o.Version
	c.Requests = []protocol.Approved{req(setMarker, map[string][]string{"description": {description}, "tags": {strings.Join(tags, ";")},
		"digest": {o.Version}})}
	c.Reasons = []string{fmt.Sprintf("take over VM %s (%s): append this provider's marker line to its description and tag %s to its tags "+
		"(what is there stays: tags %v); nothing else of it changes (no disk, no network, no cloud-init), and it is not restarted", vmid, o.Name,
		s.Tag, st.Tags),
		fmt.Sprintf("only this VM, as observed: right before it is sent, VMID %s on %s must still be a VM without a mark of Mamela's, with the "+
			"configuration digest observed (%s); otherwise nothing is sent, and Proxmox refuses it too (digest). A disk attached or detached "+
			"since (proxmox-csi) changes the digest: prepare it again", vmid, o.IDs["node"], o.Version)}
	return c, nil
}

// existingVM reads the VM a change names: it must be a VM (qemu) on the change's node.
func existingVM(c *kit.Client, ch protocol.Change) (resource, vmConfig, bool, error) {
	node, vmid, err := target(ch)
	if err != nil {
		return resource{}, vmConfig{}, false, err
	}
	gs, err := guests(c)
	if err != nil {
		return resource{}, vmConfig{}, false, err
	}
	g, ok := gs[vmid]
	if !ok || g.Type != "qemu" || g.Node != node {
		return g, vmConfig{}, false, nil
	}
	cfg, err := config(c, node, vmid)
	return g, cfg, err == nil, err
}

// mineVM says whether a VM carries the existing VM marker of the change's resource.
func mineVM(ch protocol.Change, cfg vmConfig) bool {
	name, ok := parseExistingVMMarker(cfg.Description)
	return ok && name == nameOf(ch.Resource)
}

// Done implements kit.Kind: whether an approved request is in effect already. Right before sending,
// it makes sure the VMID is still the VM the change was made for: the one to adopt (no mark of
// Mamela's, the configuration observed), or the one that carries its marker.
func (*existingVMKind) Done(c *kit.Client, ch protocol.Change, a protocol.Approved) (bool, error) {
	g, cfg, found, err := existingVM(c, ch)
	switch {
	case err != nil:
		return false, err
	case !found:
		return false, fmt.Errorf("VMID %s on %s is not a VM any more; nothing was done, observe and plan again", ch.IDs["vmid"], ch.IDs["node"])
	}
	vmid := ch.IDs["vmid"]
	if ch.Op == OpAdopt {
		switch {
		case mineVM(ch, cfg) && hasTags(cfg.Tags, a.Params["tags"]):
			return true, nil // an earlier apply adopted it
		case anyMark(cfg.Description):
			return false, fmt.Errorf("VM %s carries a mark of Mamela's now; nothing was done, observe and prepare again", vmid)
		case cfg.Template || g.Template == 1:
			return false, fmt.Errorf("VM %s is a template now; nothing was done", vmid)
		case ch.Precondition == "" || cfg.Digest != ch.Precondition:
			return false, fmt.Errorf("VM %s's configuration changed since it was prepared (a disk attached or detached, or another edit); "+
				"nothing was done, prepare again", vmid)
		}
		return false, nil
	}
	if !mineVM(ch, cfg) {
		return false, fmt.Errorf("VM %s is not %s's any more (its marker differs); nothing was done, observe and plan again", vmid, nameOf(ch.Resource))
	}
	if vmInEffect(g, cfg, a) {
		return true, nil
	}
	return false, networkReady(g.Status, cfg.Digest, ch, a)
}

// vmInEffect says whether a request's effect is there, on an existing VM.
func vmInEffect(g resource, cfg vmConfig, a protocol.Approved) bool {
	switch a.Path {
	case setConfig.Path:
		return vmConfigHas(cfg, a.Params)
	case resizeDisk.Path:
		want, err := strconv.ParseInt(strings.TrimSuffix(first(a.Params["size"]), "G"), 10, 64)
		return err == nil && first(a.Params["disk"]) == "scsi0" && cfg.DiskGiB >= want
	case startVM.Path:
		return g.Status == "running"
	case shutdownVM.Path, stopVM.Path:
		return g.Status != "running"
	}
	return false // a restart leaves no trace to tell
}

// vmConfigHas says whether a VM's configuration has every value a request sets.
func vmConfigHas(cfg vmConfig, params map[string][]string) bool {
	for k, v := range params {
		var ok bool
		switch k {
		case "digest", "description":
			continue
		case "net0":
			ok = networkMatches(cfg.Net0, first(v))
		case "ipconfig0":
			ok = networkMatches(cfg.IPConfig0, first(v))
		case "cores":
			ok = strconv.FormatInt(cfg.Cores, 10) == first(v)
		case "memory":
			ok = cfg.HasMemory && strconv.FormatInt(cfg.Memory, 10) == first(v)
		case "onboot":
			ok = boolText(cfg.Onboot) == first(v)
		case "tags":
			ok = hasTags(cfg.Tags, v)
		case "machine":
			ok = machineType(cfg.Machine) == machineType(first(v))
		case "delete":
			ok = true
			for key := range strings.SplitSeq(first(v), ",") {
				if i, isPCI := hostpciIndex(key); !isPCI || cfg.HostPCI[i] != "" {
					ok = false
				}
			}
		default:
			if i, isPCI := hostpciIndex(k); isPCI {
				have, want := parsePassthrough(cfg.HostPCI[i]), parsePassthrough(first(v))
				ok = cfg.HostPCI[i] != "" && have.Host == "" && len(have.Other) == 0 &&
					have.Mapping == want.Mapping && have.PCIe == want.PCIe && have.ROMBar == want.ROMBar && have.XVGA == want.XVGA
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// Lookup implements kit.Looker: how much of a change is in effect, on the VM that carries its
// marker (on any other, nothing is).
func (*existingVMKind) Lookup(c *kit.Client, ch protocol.Change) (protocol.LookupStatus, bool, error) {
	g, cfg, found, err := existingVM(c, ch)
	switch {
	case err != nil:
		return "", true, err
	case !found || !mineVM(ch, cfg):
		return protocol.LookupNotDone, true, nil
	}
	switch ch.Op {
	case OpAdopt:
		for _, a := range ch.Requests {
			if !hasTags(cfg.Tags, a.Params["tags"]) {
				return protocol.LookupNotDone, true, nil
			}
		}
		return protocol.LookupDone, true, nil
	case OpReboot:
		// A restart leaves no trace this change can be tied to: unknown, never done.
		return protocol.LookupUnknown, true, nil
	}
	n := 0
	for _, a := range ch.Requests {
		if vmInEffect(g, cfg, a) {
			n++
		}
	}
	switch {
	case len(ch.Requests) > 0 && n == len(ch.Requests):
		return protocol.LookupDone, true, nil
	case n == 0:
		return protocol.LookupNotDone, true, nil
	}
	return protocol.LookupPartly, true, nil
}
