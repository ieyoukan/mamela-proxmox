package proxmox

import (
	"encoding/json/v2"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ieyoukan/mamela-proxmox/fakepve"
	"github.com/ieyoukan/mamela/provider/protocol"
)

// The cases' named VM: VM 160 on node pve3, which is not the settings' node (pve1), outside the pool
// and the VMID range. Its values are fictional.

// namedVMSettings are the cases' settings with VM 160 on pve3 named, with an access.
func namedVMSettings(access string) GuardSettings {
	s := settings
	s.Named = []NamedGuest{{Node: "pve3", VMID: 160, Type: "qemu", Access: access}}
	return s
}

// namedVMFacts are healthy facts for settings: the token holds exactly their grants, named VM 160
// runs on pve3 (in no pool, its scsi0 on the disk storage), and someone else's VM 161 runs beside it.
func namedVMFacts(s GuardSettings) *Facts {
	f := namedFacts(s)
	f.Guests = slices.DeleteFunc(f.Guests, func(g Guest) bool { return g.VMID == 150 || g.VMID == 151 })
	f.Guests = append(f.Guests,
		Guest{VMID: 160, Type: "qemu", Node: "pve3", Name: "k3s-a", Status: "running", Uptime: 86400, ConfigDigest: "v", MemoryMiB: 8192, DiskGiB: 32,
			DiskStorage: "local-lvm"},
		Guest{VMID: 161, Type: "qemu", Node: "pve3", Name: "neighbour", Status: "running", Uptime: 90000, ConfigDigest: "u", MemoryMiB: 4096, DiskGiB: 20,
			DiskStorage: "local-lvm"})
	f.NamedNodes = map[string]Room{"pve3": {Online: true, MemAvailable: 32 << 30, DiskTotal: 1000 << 30, DiskUsed: 100 << 30}}
	return f
}

func evmChange(op protocol.Op, node, vmid string, reqs ...protocol.Approved) protocol.Change {
	return protocol.Change{Resource: "ProxmoxExistingVM k3s-a", Kind: KindExistingVM, Op: op, IDs: map[string]string{"node": node, "vmid": vmid},
		Requests: reqs}
}

func adoptVM(node, vmid string) protocol.Change {
	return evmChange(OpAdopt, node, vmid, req(setMarker, map[string][]string{"description": {"notes\n" + ExistingVMMarker("k3s-a") + "\n"},
		"tags": {"k3s;mamela-lab"}, "digest": {"v"}}))
}

const evmSite = `"pool":"lab","tag":"mamela-lab","vmidMin":7000,"vmidMax":7009`

// evmDecl declares an existing VM by its VMID on a node (named: Proxmox.named_vm), with the values
// it manages.
func evmDecl(name, node string, vmid int64, named bool, rest string) protocol.Resource {
	spec := `{"node":"` + node + `",` + evmSite + `,"vmid":` + strconv.FormatInt(vmid, 10)
	if named {
		spec += `,"named":true`
	}
	if rest != "" {
		spec += "," + rest
	}
	return declare(KindExistingVM, name, spec+`}`)
}

// csiDisk is a volume proxmox-csi attaches to a VM (a Kubernetes PersistentVolume).
const csiDisk = "local-lvm:vm-9999-pvc-0a1b2c3d,size=10G,backup=0,iothread=1"

// prodVM is a production VM made long ago by Terraform, which no longer manages it: running for a
// day, on pve3 in no pool, with notes and tags people rely on, its boot disk scsi0, a volume of
// proxmox-csi (scsi1) and its cloud-init drive (ide2).
func prodVM() fakepve.VM {
	return fakepve.VM{VMID: 160, Name: "k3s-a", Node: "pve3", Cores: 4, Memory: 8192, DiskGiB: 32, Running: true, Uptime: 86400, Onboot: true,
		Tags: "k3s", Description: "k3s server (made with Terraform)\n", Net0: "virtio=BC:24:11:00:01:60,bridge=vmbr0",
		Drives: map[string]string{"scsi1": csiDisk, "ide2": "local-lvm:vm-160-cloudinit,media=cdrom"}}
}

// namedVMWorld is a cluster with production VM 160 on pve3 (named), someone else's VM 161 beside
// it, container 162 on pve3, VM 7004 (made by hand, in the pool and the range), and VM 7003, which
// Mamela made (a ProxmoxVM: its marker).
func namedVMWorld() *fakepve.Server {
	f := fakepve.New()
	f.Put(prodVM())
	neighbour := prodVM()
	neighbour.VMID, neighbour.Name, neighbour.Description, neighbour.Drives = 161, "neighbour", "someone else's\n", nil
	f.Put(neighbour)
	ct := handmade(162, "ct")
	ct.Node, ct.Pool = "pve3", ""
	f.Put(ct)
	f.Put(fakepve.VM{VMID: 7004, Name: "byhand", Node: "pve1", Pool: "lab", Cores: 2, Memory: 2048, DiskGiB: 20, Running: true, Tags: "x",
		Description: "made by hand\n"})
	f.Put(fakepve.VM{VMID: 7003, Name: "made", Node: "pve1", Pool: "lab", Cores: 1, Memory: 1024, DiskGiB: 10, Running: true, Tags: "mamela-lab",
		Description: marker{Name: "made", Image: "ubuntu-24.04", Network: "dhcp"}.String()})
	return f
}

func evmState(t *testing.T, o protocol.Observed) ExistingVMState {
	t.Helper()
	var st ExistingVMState
	if len(o.State) > 0 {
		if err := json.Unmarshal(o.State, &st); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// attach is proxmox-csi attaching (or, with an empty drive, detaching) a volume while Mamela works:
// the VM's configuration, and so its digest, changes.
func attach(world *fakepve.Server, vmid int64, slot, drive string) {
	v := world.VMs()[vmid]
	v.Drives = maps.Clone(v.Drives)
	if drive == "" {
		delete(v.Drives, slot)
	} else {
		v.Drives[slot] = drive
	}
	v.Serial++
	world.Put(v)
}

func diffOf(t *testing.T, api *fakepve.Server, decl protocol.Resource, o protocol.Observed) protocol.DiffResult {
	t.Helper()
	var res protocol.DiffResult
	rpc(t, api, protocol.MethodDiff, protocol.DiffParams{Desired: []protocol.Resource{decl}, Observed: []protocol.Observed{o}}, &res)
	return res
}

// An existing VM's marker is one line of its own, appended to what people wrote; it is neither a
// container's nor a ProxmoxVM's, and theirs are not it.
func TestExistingVMMarker(t *testing.T) {
	notes := "k3s server (made with Terraform)\n"
	d := withLine(notes, ExistingVMMarker("k3s-a"))
	if d != notes+"Managed by Mamela (proxmox provider): VM k3s-a. Do not edit this line.\n" {
		t.Errorf("%q", d)
	}
	if name, ok := parseExistingVMMarker(d); !ok || name != "k3s-a" || !anyMark(d) {
		t.Errorf("%q: %q %v", d, name, ok)
	}
	if _, ok := parseLXCMarker(d); ok {
		t.Error("an existing VM's marker read as a container's")
	}
	if _, ok := parseMarker(d); ok {
		t.Error("an existing VM's marker read as a ProxmoxVM's")
	}
	for _, other := range []string{LXCMarker("k3s-a"), marker{Name: "k3s-a", Image: "ubuntu-24.04", Network: "dhcp"}.String(),
		ExistingVMMarker("a") + "\n" + ExistingVMMarker("b")} {
		if name, ok := parseExistingVMMarker(other); ok {
			t.Errorf("%q: read as existing VM %q's marker", other, name)
		}
	}
}

// A VM (qemu) can be named on any node of the cluster, not only the settings' node, with either
// access.
func TestParseNamedVMSettings(t *testing.T) {
	base := strings.TrimSuffix(goodSettings, "}")
	s, err := ParseGuardSettings([]byte(base + `,"named":[{"node":"pve3","vmid":160,"type":"qemu","access":"observe"},` +
		`{"node":"pve2","vmid":161,"type":"qemu","access":"change"},{"node":"pve2","vmid":150,"type":"lxc","access":"change"}]}`))
	if err != nil || len(s.Named) != 3 || s.Named[0] != (NamedGuest{Node: "pve3", VMID: 160, Type: "qemu", Access: "observe"}) {
		t.Fatalf("%+v %v", s.Named, err)
	}
	if got := s.namedNodes(); !slices.Equal(got, []string{"pve2", "pve3"}) {
		t.Errorf("named nodes: %v", got)
	}
	if _, err := ParseGuardSettings([]byte(base + `,"named":[{"node":"pve3","vmid":7005,"type":"qemu","access":"change"}]}`)); err == nil ||
		!strings.Contains(err.Error(), "put the guest in pool lab") {
		t.Errorf("a named VM in the range: %v", err)
	}
}

// A named VM's grants are on its /vms/<vmid> only, in two steps, with roles of their own: VM.Audit to
// observe it, then what an existing VM's operations need there; never VM.Allocate (no delete).
func TestNamedVMPermissions(t *testing.T) {
	m := New().Manifest()
	grant := func(access string) Grant {
		for _, g := range Grants(m, namedVMSettings(access)) {
			if g.Path == "/vms/160" {
				return g
			}
		}
		t.Fatalf("%s: no grant on /vms/160", access)
		return Grant{}
	}
	if g := grant(AccessObserve); !slices.Equal(g.Privs, []string{"VM.Audit"}) || role(namedVMSettings(AccessObserve), "/vms/160") != RoleNamedVMObserve {
		t.Errorf("observe: %+v", g)
	}
	g := grant(AccessChange)
	if !slices.Equal(g.Privs, []string{"VM.Audit", "VM.Config.CPU", "VM.Config.Disk", "VM.Config.HWType", "VM.Config.Memory", "VM.Config.Options", "VM.PowerMgmt"}) ||
		!slices.Equal(g.Reasons["VM.Config.HWType"], []string{"configure-vm"}) ||
		!slices.Equal(g.Reasons["VM.Config.Options"], []string{"configure-vm", "adopt-vm"}) ||
		!slices.Equal(g.Reasons["VM.PowerMgmt"], []string{"start-vm", "shutdown-vm", "reboot-vm", "stop-vm"}) ||
		!slices.Equal(g.Reasons["VM.Config.Disk"], []string{"grow-vm-disk"}) ||
		role(namedVMSettings(AccessChange), "/vms/160") != RoleNamedVMChange {
		t.Errorf("change: %+v", g)
	}
	for _, s := range []GuardSettings{namedVMSettings(AccessObserve), namedVMSettings(AccessChange)} {
		for _, gr := range Grants(m, s) {
			if gr.Path == "/" || gr.Path == "/vms" || strings.HasPrefix(gr.Path, "/nodes") || strings.HasPrefix(gr.Path, "/vms/") && gr.Path != "/vms/160" {
				t.Errorf("granted on %s", gr.Path)
			}
		}
	}
	// The guard holds the token to the step.
	for _, c := range []struct {
		name, access, code string
		edit               func(map[string]map[string]int)
	}{
		{"observed, and the token may change it", AccessObserve, "PVE-0101", func(p map[string]map[string]int) { p["/vms/160"]["VM.PowerMgmt"] = 1 }},
		{"to change, and the token may only read it", AccessChange, "PVE-0102", func(p map[string]map[string]int) { delete(p["/vms/160"], "VM.Config.Options") }},
		{"the token may delete it", AccessChange, "PVE-0101", func(p map[string]map[string]int) { p["/vms/160"]["VM.Allocate"] = 1 }},
		{"its neighbour", AccessChange, "PVE-0101", func(p map[string]map[string]int) { p["/vms/161"] = map[string]int{"VM.Audit": 1} }},
	} {
		s := namedVMSettings(c.access)
		f := namedVMFacts(s)
		c.edit(f.Permissions)
		if fs := Check(s, m, f, nil); !slices.Contains(codes(fs, protocol.SeverityBlock), c.code) {
			t.Errorf("%s: want %s: %+v", c.name, c.code, fs)
		}
	}
}

// The guard takes a named VM in as inside the boundary where it is named, on a node that is not the
// settings' node, for an existing VM's changes, once its access is "change"; it refuses every
// request that would touch another disk, and everything else about it stays as it was.
func TestNamedVMGuard(t *testing.T) {
	m := New().Manifest()
	s := namedVMSettings(AccessChange)
	configure := evmChange(OpConfigureVM, "pve3", "160", req(setExistingVMConfig, map[string][]string{"memory": {"12288"}, "onboot": {"1"}, "digest": {"v"}}))
	grow := evmChange(OpGrow, "pve3", "160", req(resizeDisk, map[string][]string{"disk": {"scsi0"}, "size": {"40G"}, "digest": {"v"}}))
	start := evmChange(OpStart, "pve3", "160", req(startVM, nil))
	reboot := evmChange(OpReboot, "pve3", "160", req(rebootVM, nil))
	fs := Check(s, m, namedVMFacts(s), []protocol.Change{adoptVM("pve3", "160"), configure, grow, reboot})
	if b := codes(fs, protocol.SeverityBlock); len(b) > 0 {
		t.Fatalf("a named VM's changes block: %+v", fs)
	}
	for _, want := range []string{"or on the 1 named guest(s)", "on pve3 after the named guests' changes' 4096 MiB", "storage local-lvm on pve3 would be"} {
		if !slices.ContainsFunc(fs, func(f protocol.Finding) bool { return strings.Contains(f.Message, want) }) {
			t.Errorf("no finding says %q: %+v", want, fs)
		}
	}
	set := func(params map[string][]string) protocol.Change {
		return evmChange(OpConfigureVM, "pve3", "160", protocol.Approved{Method: "PUT", Path: setConfig.Path, Params: params})
	}
	for _, c := range []struct {
		name     string
		settings GuardSettings
		edit     func(f *Facts)
		changes  []protocol.Change
		code     string
		why      string
	}{
		{"observed only", namedVMSettings(AccessObserve), nil, []protocol.Change{adoptVM("pve3", "160")}, "PVE-0304", `set access = "change"`},
		{"observed only: its start", namedVMSettings(AccessObserve), nil, []protocol.Change{start}, "PVE-0304", `set access = "change"`},
		{"not named: its neighbour", s, nil, []protocol.Change{adoptVM("pve3", "161")}, "PVE-0304", "no guest is named with it"},
		{"on another node than named", s, nil, []protocol.Change{adoptVM("pve1", "160")}, "PVE-0304", `node "pve1" is not pve3, where guest 160 is named`},
		{"a ProxmoxVM's change", s, nil, []protocol.Change{{Resource: "ProxmoxVM x", Kind: Kind, Op: OpResize, IDs: map[string]string{"node": "pve3", "vmid": "160"},
			Requests: []protocol.Approved{req(setSize, map[string][]string{"cores": {"8"}, "digest": {"v"}}), req(rebootVM, nil)}}},
			"PVE-0304", "only a ProxmoxExistingVM's changes may reach it"},
		{"deleting it", s, nil, []protocol.Change{{Resource: "ProxmoxVM x", Kind: Kind, Op: OpDelete, IDs: map[string]string{"node": "pve3", "vmid": "160"},
			Requests: []protocol.Approved{req(stopVM, nil), req(deleteVM, map[string][]string{"destroy-unreferenced-disks": {"1"}})}}},
			"PVE-0304", "Mamela never deletes a named guest"},
		{"a container's change", s, nil, []protocol.Change{namedChange(OpStartLXC, "pve3", "160", req(startLXC, nil))}, "PVE-0304", "only a ProxmoxExistingVM's"},
		{"a disk of proxmox-csi", s, nil, []protocol.Change{set(map[string][]string{"scsi1": {"none"}, "digest": {"v"}})}, "PVE-0304", "it sets scsi1 of VM 160"},
		{"detaching a disk", s, nil, []protocol.Change{set(map[string][]string{"delete": {"scsi1"}, "digest": {"v"}})}, "PVE-0304", "removes only hostpci0, hostpci1, hostpci2, hostpci3 of an existing VM (never a disk)"},
		{"its cloud-init drive", s, nil, []protocol.Change{set(map[string][]string{"ide2": {"none,media=cdrom"}})}, "PVE-0304", "it sets ide2"},
		{"growing another disk", s, nil, []protocol.Change{evmChange(OpGrow, "pve3", "160",
			req(resizeDisk, map[string][]string{"disk": {"scsi1"}, "size": {"20G"}, "digest": {"v"}}))}, "PVE-0304", `grows disk "scsi1"`},
		{"scsi0 elsewhere", s, func(f *Facts) { f.Guests[3].DiskStorage = "ceph" }, []protocol.Change{grow}, "PVE-0304", `on storage "ceph"`},
		{"another request", s, nil, []protocol.Change{evmChange(OpConfigureVM, "pve3", "160", req(resetVM, nil))}, "PVE-0304", "is not a request of an existing VM's"},
		{"a description without its marker", s, nil, []protocol.Change{evmChange(OpAdopt, "pve3", "160",
			req(setMarker, map[string][]string{"description": {"replaced"}, "tags": {"mamela-lab"}, "digest": {"v"}}))}, "PVE-0304", "does not carry the marker line"},
		{"tags without the tag", s, nil, []protocol.Change{evmChange(OpAdopt, "pve3", "160",
			req(setMarker, map[string][]string{"description": {ExistingVMMarker("k3s-a")}, "tags": {"k3s"}, "digest": {"v"}}))}, "PVE-0304", "do not keep mamela-lab"},
		{"migrated", s, func(f *Facts) { f.Guests[3].Node = "pve2" }, nil, "PVE-0305", "it was migrated"},
		{"migrated: its change", s, func(f *Facts) { f.Guests[3].Node = "pve2" }, []protocol.Change{configure}, "PVE-0304", "is on node pve2, not pve3"},
		{"a container at its VMID", s, func(f *Facts) { f.Guests[3].Type = "lxc" }, nil, "PVE-0305", "is a container (lxc), not a VM (qemu)"},
		{"in Mamela's pool", s, func(f *Facts) { f.Guests[3].Pool = "lab" }, nil, "PVE-0302", "a named guest stays where it is"},
		{"its node offline", s, func(f *Facts) { f.NamedNodes["pve3"] = Room{} }, []protocol.Change{configure}, "PVE-0003", "node pve3 (of named guests)"},
		{"memory on its node", s, func(f *Facts) {
			f.NamedNodes["pve3"] = Room{Online: true, MemAvailable: 6 << 30, DiskTotal: 1000 << 30}
		},
			[]protocol.Change{configure}, "PVE-0201", "on pve3 after the named guests' changes' 4096 MiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := namedVMFacts(c.settings)
			if c.edit != nil {
				c.edit(f)
			}
			if fs := Check(c.settings, m, f, c.changes); !blocks(fs, c.code, c.why) {
				t.Errorf("want %s to block with %q: %+v", c.code, c.why, fs)
			}
		})
	}
}

// After an apply, the guard checks the named VM on its own node too: still there, where it is
// named, and neither stopped nor restarted but by a change of the apply. A volume proxmox-csi
// attached meanwhile (its configuration changed) is not a finding; its neighbour is checked as any
// guest outside the boundary.
func TestNamedVMGuardAfter(t *testing.T) {
	s := namedVMSettings(AccessChange)
	before := NewBaseline(s, namedVMFacts(s), []protocol.Change{adoptVM("pve3", "160")})
	if len(before.Named) != 1 || before.Named[0].Guest.VMID != 160 || before.Named[0].Powered ||
		slices.ContainsFunc(before.Guests, func(g Guest) bool { return g.VMID == 160 }) {
		t.Fatalf("baseline: %+v", before)
	}
	b, _ := json.Marshal(before)
	var back Baseline
	if err := json.Unmarshal(b, &back, json.RejectUnknownMembers(true)); err != nil || len(back.Named) != 1 {
		t.Fatalf("the baseline does not read back: %v %s", err, b)
	}
	csi := namedVMFacts(s)
	csi.Guests[3].ConfigDigest = "a volume attached"
	if fs := Compare(s, before, csi); len(codes(fs, protocol.SeverityBlock)) > 0 || !slices.Contains(codes(fs, protocol.SeverityOK), "PVE-0406") {
		t.Errorf("the named VM's configuration changed: %+v", fs)
	}
	for name, c := range map[string]struct {
		edit func(f *Facts)
		code string
		why  string
	}{
		"restarted":      {func(f *Facts) { f.Guests[3].Uptime = 30 }, "PVE-0406", "restarted (uptime 86400s -> 30s), and no change of this apply restarts it"},
		"stopped":        {func(f *Facts) { f.Guests[3].Status = "stopped" }, "PVE-0406", "changed status (running -> stopped)"},
		"gone":           {func(f *Facts) { f.Guests = slices.Delete(f.Guests, 3, 4) }, "PVE-0406", "named guest 160 (k3s-a, a VM (qemu) on pve3) has disappeared"},
		"migrated":       {func(f *Facts) { f.Guests[3].Node = "pve2" }, "PVE-0406", "is not where it is named any more"},
		"its neighbour":  {func(f *Facts) { f.Guests[4].Uptime = 10 }, "PVE-0404", "guest 161 (neighbour) outside the boundary restarted"},
		"neighbour gone": {func(f *Facts) { f.Guests = f.Guests[:4] }, "PVE-0401", "guest 161 (neighbour)"},
	} {
		f := namedVMFacts(s)
		c.edit(f)
		if fs := Compare(s, before, f); !blocks(fs, c.code, c.why) {
			t.Errorf("%s: want %s %q: %+v", name, c.code, c.why, fs)
		}
	}
	// Restarted by a person's reboot-vm: the change of the apply that powers it.
	powered := NewBaseline(s, namedVMFacts(s), []protocol.Change{evmChange(OpReboot, "pve3", "160", req(rebootVM, nil))})
	f := namedVMFacts(s)
	f.Guests[3].Uptime = 30
	if fs := Compare(s, powered, f); len(codes(fs, protocol.SeverityBlock)) > 0 {
		t.Errorf("rebooted by reboot-vm: %+v", fs)
	}
}

// A named VM is declared on its node by its VMID, outside the pool and the range: observed as one to
// adopt (with what would change), adopted where it is with one request that appends the marker line
// and the tag (sent with the digest observed, never restarting it), then managed as declared:
// grown and configured without a restart, its other disks never touched nor counted as a
// difference, though proxmox-csi attaches and detaches volumes meanwhile.
func TestNamedVMAdoptedWhereItIs(t *testing.T) {
	world := namedVMWorld()
	s := namedVMSettings(AccessChange)
	world.Permissions = namedVMFacts(s).Permissions
	bare := evmDecl("k3s-a", "pve3", 160, true, "")
	in := protocol.ObserveParams{Resources: []protocol.Resource{bare}}
	o := observe(t, world, in)["ProxmoxExistingVM k3s-a"]
	if !o.Exists || !o.Adoptable || o.Owned || o.Node != nil || !maps.Equal(o.IDs, ids("pve3", 160)) {
		t.Fatalf("to adopt: %+v", o)
	}
	st := evmState(t, o)
	if st.Cores != 4 || st.MemoryMiB != 8192 || st.DiskGiB != 32 || st.DiskStorage != "local-lvm" || !st.Onboot || !st.Running ||
		st.Description != prodVM().Description || strings.Contains(string(o.State), "pvc") || strings.Contains(string(o.State), "cloudinit") {
		t.Errorf("its state (what it may manage, nothing of its other disks): %s", o.State)
	}
	// Nothing managed: nothing would change.
	if res := diffOf(t, world, bare, o); len(res.Changes) > 0 || len(res.Previews) > 0 {
		t.Fatalf("a VM managing nothing: %+v", res)
	}
	// Values declared: what would change once adopted, as previews only.
	sized := evmDecl("k3s-a", "pve3", 160, true, `"cores":6,"diskGib":40`)
	if res := diffOf(t, world, sized, o); len(res.Changes) > 0 || !slices.Equal(ops(res.Previews), []protocol.Op{OpGrow, OpConfigureVM}) {
		t.Fatalf("previews: %+v", res)
	}

	var prep protocol.PrepareResult
	rpc(t, world, protocol.MethodPrepare, protocol.PrepareParams{Op: OpAdopt, Observed: o, Desired: &bare}, &prep)
	adopt := prep.Change
	wantDescription := prodVM().Description + ExistingVMMarker("k3s-a") + "\n"
	if adopt.Precondition != o.Version || len(adopt.Requests) != 1 || adopt.Requests[0].Path != setMarker.Path ||
		!sameParams(adopt.Requests[0].Params, map[string][]string{"description": {wantDescription}, "tags": {"k3s;mamela-lab"}, "digest": {o.Version}}) {
		t.Fatalf("adopt-vm: %+v", adopt)
	}
	// Observed only, the guard refuses to adopt it.
	observeOnly := namedVMSettings(AccessObserve)
	world.Permissions = namedVMFacts(observeOnly).Permissions
	if g := guardRPC(t, world, observeOnly, protocol.GuardBefore, nil, []protocol.Change{adopt}); !blocks(g.Findings, "PVE-0304", `access "observe"`) {
		t.Fatalf("adopting a VM observed only: %+v", g.Findings)
	}
	world.Permissions = namedVMFacts(s).Permissions

	// proxmox-csi attaches a volume between prepare and apply: the adoption is based on a digest that
	// is gone, and nothing is sent.
	attach(world, 160, "scsi2", "local-lvm:vm-9999-pvc-9f8e,size=5G")
	world.Sent = nil
	if err := applyLXC(t, world, adopt); err == nil || !strings.Contains(err.Error(), "changed since it was prepared") {
		t.Fatalf("adopting with a stale digest: %v", err)
	}
	if sent := world.SentTo(160); len(sent) > 0 {
		t.Fatalf("sent with a stale digest: %v", sent)
	}
	// Prepared again, it is adopted, with the guard before and after.
	o = observe(t, world, in)["ProxmoxExistingVM k3s-a"]
	rpc(t, world, protocol.MethodPrepare, protocol.PrepareParams{Op: OpAdopt, Observed: o, Desired: &bare}, &prep)
	before := guardRPC(t, world, s, protocol.GuardBefore, nil, []protocol.Change{prep.Change})
	if b := codes(before.Findings, protocol.SeverityBlock); len(b) > 0 {
		t.Fatalf("adopting the named VM blocks: %+v", before.Findings)
	}
	if err := applyLXC(t, world, prep.Change); err != nil {
		t.Fatal(err)
	}
	if sent := world.SentTo(160); !slices.Equal(sent, []string{"PUT /nodes/pve3/qemu/160/config description,digest,tags"}) {
		t.Fatalf("adopting sent %v", sent)
	}
	after := guardRPC(t, world, s, protocol.GuardAfter, before.Baseline, nil)
	if b := codes(after.Findings, protocol.SeverityBlock); len(b) > 0 || !slices.Contains(codes(after.Findings, protocol.SeverityOK), "PVE-0406") {
		t.Fatalf("after adopting: %+v", after.Findings)
	}
	v := world.VMs()[160]
	if v.Description != wantDescription || v.Tags != "k3s;mamela-lab" || v.Pool != "" || v.Node != "pve3" || !v.Running || v.Uptime != 86400 ||
		v.Cores != 4 || v.Memory != 8192 || v.DiskGiB != 32 || len(v.Drives) != 3 || v.Drives["scsi1"] != csiDisk {
		t.Fatalf("adopted: %+v", v)
	}

	// Mamela's now (listed by its marker though it is in no pool), a running node; in sync, and
	// still in sync as proxmox-csi detaches and attaches volumes.
	for _, edit := range []func(){func() {}, func() { attach(world, 160, "scsi1", "") }, func() { attach(world, 160, "scsi5", csiDisk) }} {
		edit()
		o = observe(t, world, in)["ProxmoxExistingVM k3s-a"]
		if !o.Owned || o.Adoptable || o.Node == nil || o.Node.ID != 160 || !o.Node.Running || o.Node.UptimeSeconds != 86400 {
			t.Fatalf("adopted: %+v", o)
		}
		if res := diffOf(t, world, bare, o); len(res.Changes) > 0 {
			t.Fatalf("a volume of proxmox-csi is a difference: %+v", res.Changes)
		}
	}

	// Values declared: the boot disk first, then the rest, none restarting it.
	world.Sent = nil
	for round := 0; round < 3; round++ {
		o = observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{sized}})["ProxmoxExistingVM k3s-a"]
		res := diffOf(t, world, sized, o)
		if round == 2 {
			if len(res.Changes) > 0 {
				t.Fatalf("not converged: %+v", res.Changes)
			}
			break
		}
		want := []protocol.Op{OpGrow, OpConfigureVM}[round]
		if !slices.Equal(ops(res.Changes), []protocol.Op{want}) {
			t.Fatalf("round %d: %v", round, ops(res.Changes))
		}
		if round == 1 && !slices.ContainsFunc(res.Changes[0].Reasons, func(w string) bool { return strings.Contains(w, "Mamela does not restart it") }) {
			t.Errorf("configure-vm does not say it is not restarted: %v", res.Changes[0].Reasons)
		}
		if g := guardRPC(t, world, s, protocol.GuardBefore, nil, res.Changes); len(codes(g.Findings, protocol.SeverityBlock)) > 0 {
			t.Fatalf("round %d blocks: %+v", round, g.Findings)
		}
		if err := applyLXC(t, world, res.Changes[0]); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range world.SentTo(160) {
		if strings.Contains(x, "/status/") || strings.Contains(x, "scsi1") || strings.Contains(x, "ide2") || strings.Contains(x, "delete") {
			t.Errorf("sent %s", x)
		}
	}
	v = world.VMs()[160]
	if v.Cores != 6 || v.DiskGiB != 40 || !v.Running || v.Uptime != 86400 || v.Drives["scsi5"] != csiDisk || v.Drives["ide2"] == "" {
		t.Errorf("managed: %+v", v)
	}

	// A volume attached between plan and apply: Proxmox refuses the change (its digest), nothing
	// changes, and the next plan is based on the new digest.
	more := evmDecl("k3s-a", "pve3", 160, true, `"cores":6,"diskGib":40,"memoryMib":12288`)
	o = observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{more}})["ProxmoxExistingVM k3s-a"]
	res := diffOf(t, world, more, o)
	if !slices.Equal(ops(res.Changes), []protocol.Op{OpConfigureVM}) {
		t.Fatalf("%v", ops(res.Changes))
	}
	attach(world, 160, "scsi6", csiDisk)
	if err := applyLXC(t, world, res.Changes[0]); err == nil {
		t.Fatal("a change with the digest before a volume attached is applied")
	}
	if v := world.VMs()[160]; v.Memory != 8192 {
		t.Fatalf("changed with a stale digest: %+v", v)
	}
	o = observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{more}})["ProxmoxExistingVM k3s-a"]
	res = diffOf(t, world, more, o)
	if len(res.Changes) != 1 || res.Changes[0].Precondition != o.Version {
		t.Fatalf("planned again: %+v", res.Changes)
	}
	if err := applyLXC(t, world, res.Changes[0]); err != nil || world.VMs()[160].Memory != 12288 {
		t.Fatalf("applied again: %v", err)
	}
	// The neighbour was never touched.
	if sent := world.SentTo(161); len(sent) > 0 {
		t.Errorf("sent to the neighbour: %v", sent)
	}
}

// Removing a named VM from the declaration never deletes it: the kind has no removing operation, an
// undeclared VM with its marker is reported for Mamela to keep, no diff changes it, and no explicit
// operation deletes it.
func TestNamedVMRemovedIsKept(t *testing.T) {
	m := New().Manifest()
	if op, ok := m.RemoveOp(KindExistingVM); ok {
		t.Fatalf("ProxmoxExistingVM removes (%s)", op.Op)
	}
	for _, k := range m.Kinds {
		if k.Kind != KindExistingVM {
			continue
		}
		for _, o := range k.Operations {
			for _, c := range o.Calls {
				if c.Method == "DELETE" {
					t.Errorf("%s sends %s %s", o.Op, c.Method, c.Path)
				}
			}
		}
	}
	world := namedVMWorld()
	v := world.VMs()[160]
	v.Description, v.Tags = withLine(v.Description, ExistingVMMarker("k3s-a")), "k3s;mamela-lab"
	world.Put(v)
	// Not declared (and so not named by a declaration), in no pool: not listed at all (the token
	// sees it only by its grant); with a pool, reported as Mamela's to keep.
	if o, ok := observe(t, world, protocol.ObserveParams{})["ProxmoxExistingVM k3s-a"]; ok {
		t.Errorf("observed without its declaration: %+v", o)
	}
	v.Pool = "other"
	world.Put(v)
	o := observe(t, world, protocol.ObserveParams{})["ProxmoxExistingVM k3s-a"]
	if !o.Owned {
		t.Fatalf("undeclared: %+v", o)
	}
	var res protocol.DiffResult
	rpc(t, world, protocol.MethodDiff, protocol.DiffParams{Observed: []protocol.Observed{o}}, &res)
	if len(res.Changes) > 0 {
		t.Errorf("an undeclared VM has changes: %+v", res.Changes)
	}
	for _, op := range []protocol.Op{OpDelete, OpDeleteLXC, OpReset} {
		if _, err := New().Prepare(t.Context(), protocol.PrepareParams{Op: op, Observed: o}); err == nil {
			t.Errorf("%s of an existing VM is prepared", op)
		}
	}
}

// What a declaration of an existing VM cannot be, and what is never adopted: a VMID outside the
// range without being named, one in the range named, a container, a VM on another node, a VM
// Mamela made (ProxmoxVM), a template; adopting one not to adopt, restarting one not Mamela's.
func TestExistingVMRefused(t *testing.T) {
	world := namedVMWorld()
	for name, c := range map[string]struct {
		decl protocol.Resource
		why  string
	}{
		"outside, not named":  {evmDecl("k3s-a", "pve3", 160, false, ""), "name it in [provider.proxmox.guard]"},
		"named in the range":  {evmDecl("byhand", "pve1", 7004, true, ""), "not named"},
		"named, not a VMID":   {evmDecl("x", "pve3", 99, true, ""), "not a Proxmox VMID"},
		"no node":             {evmDecl("x", "", 160, true, ""), "node, pool and tag are required"},
		"a value of the disk": {evmDecl("k3s-a", "pve3", 160, true, `"diskGib":0`), "diskGib must be 1 or more"},
		"a network":           {evmDecl("k3s-a", "pve3", 160, true, `"network":{"mode":"dhcp"}`), `unknown object member name "network"`},
		"an image":            {evmDecl("k3s-a", "pve3", 160, true, `"image":"ubuntu-24.04"`), `unknown object member name "image"`},
	} {
		var res protocol.ObserveResult
		if err := call(t, world, protocol.MethodObserve, protocol.ObserveParams{Resources: []protocol.Resource{c.decl}}, &res); err == nil ||
			!strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %q", name, err, c.why)
		}
	}
	got := observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{
		evmDecl("ct", "pve3", 162, true, ""), evmDecl("elsewhere", "pve2", 160, true, ""), evmDecl("none", "pve3", 170, true, ""),
		evmDecl("made", "pve1", 7003, false, "")}})
	for id, why := range map[string]string{
		"ProxmoxExistingVM ct":        "is a container (lxc), not a VM",
		"ProxmoxExistingVM elsewhere": "VM 160 is on node pve3, and the declaration names it on pve2 (was it migrated?)",
		"ProxmoxExistingVM none":      `[[provider.proxmox.guard.named]]: node "pve3", vmid 170, type "qemu"`,
		"ProxmoxExistingVM made":      "carries a mark of Mamela's that is not an existing VM's marker",
	} {
		o := got[id]
		if o.Exists || o.Adoptable || !strings.Contains(evmState(t, o).Missing, why) {
			t.Errorf("%s: %+v %q, want %q", id, o, evmState(t, o).Missing, why)
		}
		res := diffOf(t, world, evmDecl(strings.TrimPrefix(id, "ProxmoxExistingVM "), "pve3", 160, true, ""), o)
		if len(res.Changes) != 1 || res.Changes[0].Op != OpCreateExistingVM || len(res.Changes[0].Requests) > 0 {
			t.Errorf("%s: %+v", id, res.Changes)
		}
	}
	// In the pool and the range, not named: adopted as a named one is.
	byhand := evmDecl("byhand", "pve1", 7004, false, "")
	o := observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{byhand}})["ProxmoxExistingVM byhand"]
	if !o.Adoptable {
		t.Fatalf("byhand: %+v", o)
	}
	// Adopting what is not to adopt, and restarting what is not Mamela's, are refused with nothing
	// prepared.
	for name, c := range map[string]struct {
		op   protocol.Op
		edit func(*protocol.Observed, *ExistingVMState)
		decl *protocol.Resource
	}{
		"not adoptable":     {OpAdopt, func(o *protocol.Observed, _ *ExistingVMState) { o.Adoptable = false }, &byhand},
		"no declaration":    {OpAdopt, func(*protocol.Observed, *ExistingVMState) {}, nil},
		"another pool":      {OpAdopt, func(_ *protocol.Observed, s *ExistingVMState) { s.Pool = "prod" }, &byhand},
		"another VMID":      {OpAdopt, func(o *protocol.Observed, _ *ExistingVMState) { o.IDs = ids("pve1", 7005) }, &byhand},
		"marked":            {OpAdopt, func(_ *protocol.Observed, s *ExistingVMState) { s.Description += LXCMarker("x") }, &byhand},
		"too long notes":    {OpAdopt, func(_ *protocol.Observed, s *ExistingVMState) { s.Description = strings.Repeat("x", 8150) }, &byhand},
		"reboot, not owned": {OpReboot, func(*protocol.Observed, *ExistingVMState) {}, nil},
		"stop, not owned":   {OpStop, func(*protocol.Observed, *ExistingVMState) {}, nil},
	} {
		x := o
		x.IDs = maps.Clone(o.IDs)
		st := evmState(t, o)
		c.edit(&x, &st)
		x.State, _ = json.Marshal(st)
		if r, err := New().Prepare(t.Context(), protocol.PrepareParams{Op: c.op, Observed: x, Desired: c.decl}); err == nil ||
			!strings.Contains(err.Error(), "nothing was done") {
			t.Errorf("%s: %+v %v", name, r.Change, err)
		}
	}
	// A VM adopted as an existing VM is never found again by a ProxmoxVM declaration (a Terraform
	// import, whose adopt-vm replaces the description).
	v := world.VMs()[7004]
	v.Description = withLine(v.Description, ExistingVMMarker("byhand"))
	world.Put(v)
	tf := declare(Kind, "byhand", vmSpec)
	var res protocol.ObserveResult
	rpc(t, world, protocol.MethodObserve, protocol.ObserveParams{Resources: []protocol.Resource{tf},
		Adopting: []protocol.Adopting{{Resource: "ProxmoxVM byhand", IDs: ids("pve1", 7004)}}}, &res)
	for _, x := range res.Resources {
		if x.ID == "ProxmoxVM byhand" && (x.Adoptable || x.Exists) {
			t.Errorf("a ProxmoxVM declaration adopts an existing VM: %+v", x)
		}
	}
}

// An adoption and the changes after it, each interrupted (not sent, or its answer lost), are looked
// up truly and recovered by applying again: what took effect is never sent twice.
func TestExistingVMInterruptedAndRetried(t *testing.T) {
	world := namedVMWorld()
	api := &faulty{api: world}
	decl := evmDecl("k3s-a", "pve3", 160, true, `"cores":6,"diskGib":40,"onboot":false`)
	in := protocol.ObserveParams{Resources: []protocol.Resource{decl}}
	o := observe(t, api, in)["ProxmoxExistingVM k3s-a"]
	var prep protocol.PrepareResult
	rpc(t, api, protocol.MethodPrepare, protocol.PrepareParams{Op: OpAdopt, Observed: o, Desired: &decl}, &prep)
	adopt := prep.Change
	for _, c := range []struct {
		fault string
		want  protocol.LookupStatus
	}{{"not-sent", protocol.LookupNotDone}, {"lost", protocol.LookupDone}} {
		api.fault = c.fault
		if err := applyLXC(t, api, adopt); err == nil {
			t.Fatalf("an adopt %s is done", c.fault)
		}
		if s := lookupLXC(t, api, adopt); s != c.want {
			t.Fatalf("adopt %s: %s", c.fault, s)
		}
	}
	serial := world.VMs()[160].Serial
	if err := applyLXC(t, api, adopt); err != nil || world.VMs()[160].Serial != serial {
		t.Fatalf("applying the adopt again sends it again: %v", err)
	}
	n := 0
	for round := 0; round < 3; round++ {
		o := observe(t, api, in)["ProxmoxExistingVM k3s-a"]
		var res protocol.DiffResult
		rpc(t, api, protocol.MethodDiff, protocol.DiffParams{Desired: in.Resources, Observed: []protocol.Observed{o}}, &res)
		for _, c := range res.Changes {
			fault, want := "not-sent", protocol.LookupNotDone
			if n%2 == 1 {
				fault, want = "lost", protocol.LookupDone
			}
			n++
			api.fault = fault
			if err := applyLXC(t, api, c); err == nil {
				t.Fatalf("%s with its request %s is done", c.Op, fault)
			}
			if s := lookupLXC(t, api, c); s != want {
				t.Fatalf("%s %s: lookup %s, want %s", c.Op, fault, s, want)
			}
			if err := applyLXC(t, api, c); err != nil {
				t.Fatalf("%s again: %v", c.Op, err)
			}
			if s := lookupLXC(t, api, c); s != protocol.LookupDone {
				t.Fatalf("%s applied: %s", c.Op, s)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d changes, want 2 (the boot disk, the rest of the configuration)", n)
	}
	if v := world.VMs()[160]; v.Cores != 6 || v.DiskGiB != 40 || v.Onboot || !v.Running || v.Drives["scsi1"] != csiDisk {
		t.Errorf("k3s-a: %+v", v)
	}
}

// The plan for an existing VM: only the values declared; a smaller disk, a VM without scsi0, power,
// and a VM moved are shown as what Mamela never does or as late power changes.
func TestExistingVMChanges(t *testing.T) {
	owned := func(st ExistingVMState) protocol.Observed {
		st.Tagged = true
		b, _ := json.Marshal(st)
		return protocol.Observed{ID: "ProxmoxExistingVM k3s-a", Kind: KindExistingVM, Name: "k3s-a", Exists: true, Owned: true,
			IDs: ids("pve3", 160), Version: "d1", State: b}
	}
	base := ExistingVMState{Cores: 4, Sockets: 2, MemoryMiB: 8192, DiskGiB: 32, DiskStorage: "local-lvm", Running: true, Tags: []string{"mamela-lab"}}
	diff := func(rest string, st ExistingVMState) []protocol.Change {
		t.Helper()
		res, err := New().Diff(t.Context(), protocol.DiffParams{Desired: []protocol.Resource{evmDecl("k3s-a", "pve3", 160, true, rest)},
			Observed: []protocol.Observed{owned(st)}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Changes
	}
	if cs := diff("", base); len(cs) > 0 {
		t.Errorf("nothing declared: %+v", cs)
	}
	cs := diff(`"cores":8`, base)
	if !slices.Equal(ops(cs), []protocol.Op{OpConfigureVM}) || !strings.Contains(cs[0].Reasons[0], "of each of its 2 sockets: 8 -> 16 vCPUs") ||
		!sameParams(cs[0].Requests[0].Params, map[string][]string{"cores": {"8"}, "digest": {"d1"}}) {
		t.Errorf("cores: %+v", cs)
	}
	if cs := diff(`"diskGib":20`, base); !slices.Equal(ops(cs), []protocol.Op{OpShrink}) || len(cs[0].Requests) > 0 {
		t.Errorf("a smaller disk: %+v", cs)
	}
	noSCSI0 := base
	noSCSI0.DiskGiB, noSCSI0.DiskStorage = 0, ""
	if cs := diff(`"diskGib":40`, noSCSI0); !slices.Equal(ops(cs), []protocol.Op{OpOtherDisks}) || len(cs[0].Requests) > 0 {
		t.Errorf("no scsi0: %+v", cs)
	}
	if cs := diff(`"power":"stopped"`, base); !slices.Equal(ops(cs), []protocol.Op{OpShutdown}) || !cs[0].Late {
		t.Errorf("stopped: %+v", cs)
	}
	stopped := base
	stopped.Running = false
	if cs := diff(`"power":"running"`, stopped); !slices.Equal(ops(cs), []protocol.Op{OpStart}) || !cs[0].Late {
		t.Errorf("running: %+v", cs)
	}
	inPool := base
	inPool.Pool = "lab"
	if cs := diff(`"cores":8`, inPool); !slices.Equal(ops(cs), []protocol.Op{OpMove}) || len(cs[0].Requests) > 0 {
		t.Errorf("a named VM in the pool: %+v", cs)
	}
	untagged := base
	untagged.Tags = []string{"k3s"}
	o := owned(untagged)
	untagged.Tagged = false
	o.State, _ = json.Marshal(untagged)
	res, _ := New().Diff(t.Context(), protocol.DiffParams{Desired: []protocol.Resource{evmDecl("k3s-a", "pve3", 160, true, "")}, Observed: []protocol.Observed{o}})
	if !slices.Equal(ops(res.Changes), []protocol.Op{OpConfigureVM}) || !sameParams(res.Changes[0].Requests[0].Params,
		map[string][]string{"tags": {"k3s;mamela-lab"}, "digest": {"d1"}}) {
		t.Errorf("its tag taken off: %+v", res.Changes)
	}
	// No change of an existing VM restarts it.
	for _, rest := range []string{`"cores":8,"memoryMib":16384,"diskGib":64,"onboot":true`, `"power":"stopped"`} {
		for _, c := range diff(rest, base) {
			for _, r := range c.Requests {
				if r.Path == rebootVM.Path || r.Path == resetVM.Path || r.Path == stopVM.Path {
					t.Errorf("%s restarts it: %+v", c.Op, c)
				}
			}
		}
	}
}

// Low memory on a named VM's node does not stop a change that takes none (adopting it: its
// description and tags): it is a warning. A change that takes memory there is still blocked.
func TestNamedVMLowMemoryAdopt(t *testing.T) {
	s := namedVMSettings(AccessChange)
	m := New().Manifest()
	f := namedVMFacts(s)
	f.NamedNodes["pve3"] = Room{Online: true, MemAvailable: 1 << 30, DiskTotal: 1000 << 30}
	fs := Check(s, m, f, []protocol.Change{adoptVM("pve3", "160")})
	if slices.Contains(codes(fs, protocol.SeverityBlock), "PVE-0201") || !slices.Contains(codes(fs, protocol.SeverityWarn), "PVE-0201") {
		t.Fatalf("adopting on a node low on memory: want a PVE-0201 warning, not a block: %+v", fs)
	}
}

// The same on the settings' node: a change that takes no memory is not blocked by low memory.
func TestLowMemoryNoMemoryChange(t *testing.T) {
	s := namedVMSettings(AccessChange)
	m := New().Manifest()
	f := namedVMFacts(s)
	f.MemAvailable = 1 << 30
	if fs := Check(s, m, f, nil); slices.Contains(codes(fs, protocol.SeverityBlock), "PVE-0201") {
		t.Fatalf("no change at all, low memory: blocked: %+v", fs)
	}
}
