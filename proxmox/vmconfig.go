package proxmox

import (
	"slices"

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
//   - the guard's list of what an existing VM's change may send (existingVMParams).
//
// A key that is not in the table is never sent and never compared.

// When Proxmox applies a change of a key to a running VM.
const (
	appliesNow       = "now"        // at once (an option Proxmox reads when it needs it)
	appliesNextStart = "next-start" // pending until the VM next starts (unless its hotplug applies it)
)

// vmKey is one row of the table.
type vmKey struct {
	// Key is the configuration's key.
	Key string
	// Field is the member of the existing VM's spec that declares it (ExistingVMSpec).
	Field string
	// Applies is when Proxmox applies a change of it to a running VM.
	Applies string
	// Privs are what Proxmox checks on the VM to change it (check_vm_modify_config_perm, PVE 9.2),
	// and Why says what it is for.
	Privs []string
	Why   string
	// Values are the only values it may have, when the catalog can say so.
	Values []string
}

// vmKeys is the table.
var vmKeys = []vmKey{
	{Key: "cores", Field: "cores", Applies: appliesNextStart, Privs: []string{"VM.Config.CPU"}, Why: "change the vCPUs"},
	{Key: "memory", Field: "memoryMib", Applies: appliesNextStart, Privs: []string{"VM.Config.Memory"}, Why: "change the memory"},
	{Key: "onboot", Field: "onboot", Applies: appliesNow, Privs: []string{"VM.Config.Options"}, Why: "start at boot (an existing VM)",
		Values: []string{"0", "1"}},
}

// vmKeyNames are every key of the table, in its order.
func vmKeyNames() []string {
	var out []string
	for _, k := range vmKeys {
		out = append(out, k.Key)
	}
	return out
}

// ConfigValues are the only values each key of PUT /nodes/{node}/qemu/{vmid}/config may have, as
// the catalog has them (catalogs/review.go).
func ConfigValues() map[string][]string {
	out := map[string][]string{}
	for _, k := range vmKeys {
		if len(k.Values) > 0 {
			out[k.Key] = slices.Clone(k.Values)
		}
	}
	return out
}

// privileges are the privileges of one key, at the pool (a VM's come from its pool's ACL).
func (k vmKey) privileges() []Privilege {
	var out []Privilege
	for _, p := range k.Privs {
		out = append(out, at(AtPool, k.Why, p))
	}
	return out
}

// configParams are the privileges of each parameter of PUT /nodes/{node}/qemu/{vmid}/config: the
// table's keys, and the parameters of the other operations (the marker, the tag, a clone's seed).
func configParams() map[string][]Privilege {
	out := map[string][]Privilege{
		"digest":      nil,
		"description": {at(AtPool, "write the marker", "VM.Config.Options")},
		"tags":        {at(AtPool, "tag the VM (once it is in the pool)", "VM.Config.Options")},
		"ide2": {at(AtPool, "attach a clone's seed", "VM.Config.CDROM"),
			at(AtImageStorage, "the seed ISO (check_volume_access)", "Datastore.Audit", "Datastore.AllocateSpace")},
	}
	for _, k := range vmKeys {
		out[k.Key] = k.privileges()
	}
	return out
}

// configureVMNeeds are configure-vm's needs: VM.Config.Options always (it puts back a tag a person
// removed), and each key's privileges only for a declaration that manages it.
func configureVMNeeds() []protocol.Need {
	type use struct {
		priv   string
		fields []string
	}
	var uses []use
	for _, k := range vmKeys {
		for _, p := range k.privileges() {
			i := slices.IndexFunc(uses, func(u use) bool { return u.priv == p.Privs[0] })
			if i < 0 {
				uses = append(uses, use{priv: p.Privs[0]})
				i = len(uses) - 1
			}
			if !slices.Contains(uses[i].fields, k.Field) {
				uses[i].fields = append(uses[i].fields, k.Field)
			}
		}
	}
	var out []protocol.Need
	for _, u := range uses {
		if u.priv == "VM.Config.Options" {
			out = append(out, atGuest(u.priv)...) // always: the tag
			continue
		}
		var tests []protocol.SpecTest
		for _, f := range u.fields {
			tests = append(tests, declares(f))
		}
		out = append(out, onlyIf(atGuest(u.priv), tests...)...)
	}
	return out
}
