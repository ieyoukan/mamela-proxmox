package proxmox

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ieyoukan/mamela/provider/protocol"
)

// The keys of a VM's configuration (qm config) that a declaration of an existing VM may manage, as
// one reviewed table (docs/design/vm-hardware.md). Everything of the provider that touches those
// keys is made from it, so that adding a key is adding one row and reviewing it:
//
//   - the form of configure-vm (setExistingVMConfig), and so the catalog's PUT .../config entry
//     (catalogs/generate.go), with the only values a key may have (catalogs/review.go);
//   - the privileges of each key (ConfigParams, the permission catalog), and so the manifest's
//     needs of configure-vm, each used only for a declaration that manages the key (ADR 0021 of
//     Mamela), and the bootstrap's grants;
//   - the guard's list of what an existing VM's change may send (existingVMParams), and what
//     "delete" may name.
//
// A key that is not in the table is never sent and never compared.

// When Proxmox applies a change of a key to a running VM.
const (
	appliesNow       = "now"        // at once (an option Proxmox reads when it needs it)
	appliesNextStart = "next-start" // pending until the VM next starts (unless its hotplug applies it)
)

// vmKey is one row of the table.
type vmKey struct {
	// Key is the configuration's key, or a family's prefix ("hostpci": hostpci0, hostpci1, ...).
	Key string
	// Family is how many keys of a family Mamela manages, from 0 (hostpci0..hostpci3); 0 for a
	// single key.
	Family int
	// Field is the member of the existing VM's spec that declares it (ExistingVMSpec).
	Field string
	// Applies is when Proxmox applies a change of it to a running VM.
	Applies string
	// Privs are what Proxmox checks on the VM to change it (check_vm_modify_config_perm, PVE 9.2),
	// and Why says what it is for. Mapping is, for a key that names a resource mapping of the
	// cluster ("pci"), its type: Proxmox also checks Mapping.Use on /mapping/<type>/<id>
	// (check_hostpci_perm), and never lets a token that is not root set a device by its address.
	Privs   []string
	Mapping string
	Why     string
	// Removable: "delete" may name it (each key of a family), to remove what the declaration no
	// longer has. No other key is ever deleted.
	Removable bool
	// Values are the only values it may have, when the catalog can say so.
	Values []string
}

// vmKeys is the table.
var vmKeys = []vmKey{
	{Key: "net0", Field: "bridge", Applies: appliesNextStart, Privs: []string{"VM.Config.Network"}, Why: "bridge of the existing primary device"},
	{Key: "ipconfig0", Field: "ipv4", Applies: appliesNextStart, Privs: []string{"VM.Config.Cloudinit"}, Why: "cloud-init primary IPv4"},
	{Key: "cores", Field: "cores", Applies: appliesNextStart, Privs: []string{"VM.Config.CPU"}, Why: "change the vCPUs"},
	{Key: "memory", Field: "memoryMib", Applies: appliesNextStart, Privs: []string{"VM.Config.Memory"}, Why: "change the memory"},
	{Key: "onboot", Field: "onboot", Applies: appliesNow, Privs: []string{"VM.Config.Options"}, Why: "start at boot (an existing VM)",
		Values: []string{"0", "1"}},
	{Key: "machine", Field: "machine", Applies: appliesNextStart, Privs: []string{"VM.Config.HWType"}, Why: "its machine type (q35 for PCI Express passthrough)",
		Values: []string{"pc", "q35"}},
	{Key: "hostpci", Family: maxHostPCI, Field: "hostpci", Applies: appliesNextStart, Privs: []string{"VM.Config.HWType"}, Mapping: "pci",
		Why: "pass a PCI device through, by a resource mapping of the cluster (only root may by its address)", Removable: true},
}

// maxHostPCI is how many PCI devices of a VM Mamela manages (hostpci0..hostpci3). A VM with one
// beyond them (hostpci4..hostpci15, which Proxmox allows) is never changed: the plan says why.
const maxHostPCI = 4

// names are a row's keys: the key, or each key of its family.
func (k vmKey) names() []string {
	if k.Family == 0 {
		return []string{k.Key}
	}
	out := make([]string, k.Family)
	for i := range out {
		out[i] = k.Key + strconv.Itoa(i)
	}
	return out
}

// vmKeyNames are every key of the table, in its order.
func vmKeyNames() []string {
	var out []string
	for _, k := range vmKeys {
		out = append(out, k.names()...)
	}
	return out
}

// removableNames are the keys "delete" may name, in the table's order.
func removableNames() []string {
	var out []string
	for _, k := range vmKeys {
		if k.Removable {
			out = append(out, k.names()...)
		}
	}
	return out
}

// deleteValues are the values "delete" may have: every set of removable keys, in the table's order,
// joined by commas ("hostpci1,hostpci3"). The catalog allows no other, so a request can never
// delete a drive (scsi1, ide2) or any other key.
func deleteValues() []string {
	keys := removableNames()
	var out []string
	for set := 1; set < 1<<len(keys); set++ {
		var names []string
		for i, k := range keys {
			if set&(1<<i) != 0 {
				names = append(names, k)
			}
		}
		out = append(out, strings.Join(names, ","))
	}
	slices.Sort(out)
	return out
}

// ConfigValues are the only values each key of PUT /nodes/{node}/qemu/{vmid}/config may have, as
// the catalog has them (catalogs/review.go).
func ConfigValues() map[string][]string {
	out := map[string][]string{}
	for _, k := range vmKeys {
		if len(k.Values) > 0 {
			for _, n := range k.names() {
				out[n] = slices.Clone(k.Values)
			}
		}
	}
	if len(removableNames()) > 0 {
		out["delete"] = deleteValues()
	}
	return out
}

// AtMapping is where a resource mapping's privileges are checked: the mapping itself. The guard's
// settings name the mappings Mamela may use ([[provider.proxmox.guard.mappings]]), and the
// bootstrap grants Mapping.Use on each of them only (Grants).
const AtMapping = "/mapping/pci/{mapping}"

// keyPrivileges are the privileges of one key, at the pool (a VM's come from its pool's ACL) and,
// for a key that names a mapping, at the mapping.
func (k vmKey) privileges() []Privilege {
	var out []Privilege
	for _, p := range k.Privs {
		out = append(out, at(AtPool, k.Why, p))
	}
	if k.Key == "net0" {
		out = append(out, at(AtBridge, "connect existing device", "SDN.Use"))
	}
	if k.Mapping != "" {
		out = append(out, at(AtMapping, "use the resource mapping a device is passed through by (check_hostpci_perm)", "Mapping.Use"))
	}
	return out
}

// configParams are the privileges of each parameter of PUT /nodes/{node}/qemu/{vmid}/config: the
// table's keys, "delete" (what removing a removable key needs: the same as setting it), and the
// parameters of the other operations (the marker, the tag, a clone's seed).
func configParams() map[string][]Privilege {
	out := map[string][]Privilege{
		"digest":      nil,
		"description": {at(AtPool, "write the marker", "VM.Config.Options")},
		"tags":        {at(AtPool, "tag the VM (once it is in the pool)", "VM.Config.Options")},
		"ide2": {at(AtPool, "attach a clone's seed", "VM.Config.CDROM"),
			at(AtImageStorage, "the seed ISO (check_volume_access)", "Datastore.Audit", "Datastore.AllocateSpace")},
	}
	var del []Privilege
	for _, k := range vmKeys {
		for _, n := range k.names() {
			out[n] = k.privileges()
		}
		if k.Removable {
			for _, p := range k.privileges() {
				if !slices.ContainsFunc(del, func(q Privilege) bool { return q.Ref == p.Ref && slices.Equal(q.Privs, p.Privs) }) {
					del = append(del, p)
				}
			}
		}
	}
	if len(del) > 0 {
		out["delete"] = del
	}
	return out
}

// configureVMNeeds are configure-vm's needs: VM.Config.Options always (it puts back a tag a person
// removed), and each key's privileges only for a declaration that manages it.
func configureVMNeeds() []protocol.Need {
	type use struct {
		ref, priv string
		fields    []string
	}
	var uses []use
	add := func(ref, priv, field string) {
		for i := range uses {
			if uses[i].ref == ref && uses[i].priv == priv {
				if !slices.Contains(uses[i].fields, field) {
					uses[i].fields = append(uses[i].fields, field)
				}
				return
			}
		}
		uses = append(uses, use{ref: ref, priv: priv, fields: []string{field}})
	}
	for _, k := range vmKeys {
		for _, p := range k.privileges() {
			add(p.Ref, p.Privs[0], k.Field)
		}
	}
	var out []protocol.Need
	for _, u := range uses {
		var n []protocol.Need
		switch u.ref {
		case AtBridge:
			n = atBridge(u.priv)
		case AtMapping:
			n = atMapping(u.priv)
		default:
			n = atGuest(u.priv)
		}
		if u.priv == "VM.Config.Options" {
			out = append(out, n...) // always: the tag
			continue
		}
		var tests []protocol.SpecTest
		for _, f := range u.fields {
			tests = append(tests, declares(f))
		}
		out = append(out, onlyIf(n, tests...)...)
	}
	return out
}

// atMapping is privileges on the resource mappings a declaration names.
func atMapping(caps ...string) []protocol.Need {
	var out []protocol.Need
	for _, c := range caps {
		out = append(out, protocol.Need{Capability: c, Target: protocol.Target{Type: "proxmox-acl", Ref: AtMapping}, Always: true})
	}
	return out
}

// --- the values of the keys ---

// Machine types as a declaration names them, and as Proxmox's configuration has them.
const (
	MachineQ35    = "q35"
	MachineI440fx = "i440fx"
)

// machineValue is the value Mamela writes for a declared machine type: Proxmox's latest of the type.
func machineValue(declared string) string {
	if declared == MachineQ35 {
		return "q35"
	}
	return "pc"
}

// machineType is the type of a VM's machine as its configuration has it: "q35", "i440fx" (also
// when it has none: Proxmox's default on x86), or "" for another (an ARM VM's virt). A version
// pinned ("pc-q35-9.2+pve1") or an option ("type=q35,viommu=intel") is the same type.
func machineType(value string) string {
	t := value
	for part := range strings.SplitSeq(value, ",") {
		if v, ok := strings.CutPrefix(part, "type="); ok {
			t = v
			break
		}
		if !strings.Contains(part, "=") {
			t = part
			break
		}
	}
	switch {
	case t == "" || t == "pc" || strings.HasPrefix(t, "pc-i440fx-") || strings.HasPrefix(t, "pc-") && !strings.Contains(t, "q35"):
		return MachineI440fx
	case t == "q35" || strings.HasPrefix(t, "pc-q35-"):
		return MachineQ35
	}
	return ""
}

// Hostpci is one PCI device passed through to a VM, by a resource mapping of the cluster
// (Datacenter > Resource Mappings), as a declaration gives it. Its JSON is the Pome's.
type Hostpci struct {
	Mapping string `json:"mapping" doc:"the id of the cluster's PCI resource mapping, which the guard's settings name ([[provider.proxmox.guard.mappings]])"`
	PCIe    bool   `json:"pcie" doc:"pass it as PCI Express (the VM's machine must be q35)"`
	ROMBar  bool   `json:"rombar" doc:"map its ROM into the guest (Proxmox's default: true)"`
	XVGA    bool   `json:"xVga" doc:"make it the VM's primary display (a GPU for a desktop; false for computing)"`
}

// HostpciList is the PCI devices passed through to a VM, the whole list: an empty one removes them
// all. Its JSON is the Pome's.
type HostpciList struct {
	Devices []Hostpci `json:"devices" doc:"each by a resource mapping of the cluster that the guard's settings name, as hostpci0, hostpci1, ... in this order; at most 4; an empty list removes them all"`
}

// mappingIDRe is what Proxmox takes for a mapping's id (pve-configid).
var mappingIDRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

// value is the device as the configuration has it: only the options that differ from Proxmox's
// defaults, in a fixed order.
func (h Hostpci) value() string {
	parts := []string{"mapping=" + h.Mapping}
	if h.PCIe {
		parts = append(parts, "pcie=1")
	}
	if !h.ROMBar {
		parts = append(parts, "rombar=0")
	}
	if h.XVGA {
		parts = append(parts, "x-vga=1")
	}
	return strings.Join(parts, ",")
}

// passthrough is a device of a VM's configuration (hostpciN), read: by a mapping (Mapping), or by
// its address (Host, which only root may set or change), with the options Mamela manages and any
// other it does not (Other: romfile, mdev, device-id, ...).
type passthrough struct {
	Mapping, Host string
	PCIe, XVGA    bool
	ROMBar        bool
	Other         []string
}

// parsePassthrough reads a hostpciN value ("mapping=gpu,pcie=1", "0000:01:00,x-vga=1").
func parsePassthrough(value string) passthrough {
	p := passthrough{ROMBar: true}
	for i, part := range strings.Split(value, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok && i == 0 {
			k, v = "host", part
		}
		switch k {
		case "mapping":
			p.Mapping = v
		case "host":
			p.Host = v
		case "pcie":
			p.PCIe = truthy(v)
		case "rombar":
			p.ROMBar = truthy(v)
		case "x-vga":
			p.XVGA = truthy(v)
		default:
			if part != "" {
				p.Other = append(p.Other, part)
			}
		}
	}
	return p
}

// truthy reads a Proxmox boolean ("1", "on", "yes", "true").
func truthy(v string) bool {
	switch strings.ToLower(v) {
	case "1", "on", "yes", "true":
		return true
	}
	return false
}

// is says whether a device of the configuration is the declared one.
func (p passthrough) is(h Hostpci) bool {
	return p.Host == "" && len(p.Other) == 0 && p.Mapping == h.Mapping && p.PCIe == h.PCIe && p.ROMBar == h.ROMBar && p.XVGA == h.XVGA
}

// unmanageable says why Mamela cannot change or remove a device of the configuration ("" when it
// can): Proxmox lets only root change a device set by its address, or with a ROM file.
func (p passthrough) unmanageable() string {
	switch {
	case p.Host != "":
		return fmt.Sprintf("it passes device %s by its address (host): only root may change or remove it; map the device in the cluster "+
			"(Datacenter > Resource Mappings > PCI) and replace it by hand with mapping=<id>, then declare it", p.Host)
	case p.Mapping == "":
		return "it names neither a mapping nor a device"
	}
	for _, o := range p.Other {
		if strings.HasPrefix(o, "romfile=") {
			return "it has a ROM file (romfile): only root may change or remove it"
		}
	}
	return ""
}

// hostpciKeys are the hostpciN keys of a configuration, by their number (any of 0..15).
func hostpciKeys(raw configFields) map[int]string {
	out := map[int]string{}
	for k := range raw {
		n, ok := strings.CutPrefix(k, "hostpci")
		if !ok {
			continue
		}
		if i, err := strconv.Atoi(n); err == nil && strconv.Itoa(i) == n {
			out[i] = raw.text(k)
		}
	}
	return out
}

// pendingKeys are the keys of the table a VM's pending configuration has (GET .../pending): values
// that Proxmox applies when it next starts, and keys it removes then.
func pendingKeys(entries []pendingEntry) []string {
	managed := vmKeyNames()
	var out []string
	for _, e := range entries {
		del := strings.Trim(string(e.Delete), `"`)
		if (len(e.Pending) > 0 || del != "" && del != "0") && slices.Contains(managed, e.Key) {
			out = append(out, e.Key)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// pendingEntry is one key of GET /nodes/{node}/qemu/{vmid}/pending: its value, the value it will
// have (pending), or that it will be removed (delete: 1, or 2 when forced).
type pendingEntry struct {
	Key     string         `json:"key"`
	Value   jsontext.Value `json:"value,omitempty"`
	Pending jsontext.Value `json:"pending,omitempty"`
	Delete  jsontext.Value `json:"delete,omitempty"` // a number, or its text
}

// sortedKeys are a map's keys, sorted (for messages).
func sortedKeys[V any](m map[int]V) []int { return slices.Sorted(maps.Keys(m)) }

// hostpciIndex is the number of a hostpciN key Mamela manages (0..maxHostPCI-1).
func hostpciIndex(key string) (int, bool) {
	n, ok := strings.CutPrefix(key, "hostpci")
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n)
	return i, err == nil && strconv.Itoa(i) == n && i >= 0 && i < maxHostPCI
}

// hostpciChanges are what makes a VM's PCI devices (observed: by key) the declared list: the keys to
// set (hostpci<i> for the i-th device, unless it is that device already), the keys to remove (those
// the VM has beyond the list), and why. blocked says why none can be made: the VM has a device
// beyond what Mamela manages (hostpci4 and above), or one to change or remove that only root may
// (passed by its address, or with a ROM file).
func hostpciChanges(declared []Hostpci, observed map[string]string) (set map[string]string, del, why []string, blocked string) {
	have := map[int]string{}
	for _, k := range slices.Sorted(maps.Keys(observed)) {
		v := observed[k]
		n, _ := strings.CutPrefix(k, "hostpci")
		i, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		if i >= maxHostPCI {
			return nil, nil, nil, fmt.Sprintf("it has %s (%s), beyond the devices Mamela manages (hostpci0..hostpci%d): remove it by hand, "+
				"or leave its devices undeclared (hostpci omitted)", k, v, maxHostPCI-1)
		}
		have[i] = v
	}
	set = map[string]string{}
	var problems []string
	for i, d := range declared {
		key := "hostpci" + strconv.Itoa(i)
		cur, ok := have[i]
		if ok && parsePassthrough(cur).is(d) {
			continue
		}
		if ok {
			if r := parsePassthrough(cur).unmanageable(); r != "" {
				problems = append(problems, fmt.Sprintf("%s (%s): %s", key, cur, r))
				continue
			}
		}
		set[key] = d.value()
		from := "(none)"
		if ok {
			from = cur
		}
		why = append(why, fmt.Sprintf("%s %s -> %s", key, from, d.value()))
	}
	for _, i := range sortedKeys(have) {
		if i < len(declared) {
			continue
		}
		key := "hostpci" + strconv.Itoa(i)
		if r := parsePassthrough(have[i]).unmanageable(); r != "" {
			problems = append(problems, fmt.Sprintf("%s (%s) is to be removed: %s", key, have[i], r))
			continue
		}
		del = append(del, key)
		why = append(why, fmt.Sprintf("remove %s (%s): the declaration passes %d device(s)", key, have[i], len(declared)))
	}
	if len(problems) > 0 {
		return nil, nil, nil, strings.Join(problems, "; ")
	}
	slices.Sort(why)
	return set, del, why, ""
}
