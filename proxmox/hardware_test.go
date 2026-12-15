package proxmox

import (
	"slices"
	"strings"
	"testing"

	"github.com/ieyoukan/mamela-proxmox/fakepve"
	"github.com/ieyoukan/mamela/provider/protocol"
)

// The cases' PCI passthrough: mapping "gpu" names a GPU on pve3 (0000:01:00, display and audio,
// IOMMU group 14 of its own), mapping "nic" a network card on pve3 that the guard's settings do not
// name. Named VM 160 runs on pve3 (namedVMFacts). The devices are fictional.

const gpuDevice = `{"mapping":"gpu","pcie":true,"rombar":true,"xVga":false}`

// passthroughSettings are the named VM's settings with mapping gpu named.
func passthroughSettings() GuardSettings {
	s := namedVMSettings(AccessChange)
	s.Mappings = []NamedMapping{{ID: "gpu"}}
	return s
}

// pve3PCI are pve3's devices: the GPU's two functions alone in group 14, a SATA controller and a
// USB controller sharing group 9, and the network card in group 20.
func pve3PCI() []PCIDevice {
	return []PCIDevice{
		{ID: "0000:00:14.0", Class: "0x0c0330", Vendor: "0x8086", Device: "0x7ae0", IOMMUGroup: 9},
		{ID: "0000:00:17.0", Class: "0x010601", Vendor: "0x8086", Device: "0x7ae2", IOMMUGroup: 9},
		{ID: "0000:01:00.0", Class: "0x030000", Vendor: "0x10de", Device: "0x1c03", IOMMUGroup: 14},
		{ID: "0000:01:00.1", Class: "0x040300", Vendor: "0x10de", Device: "0x10f1", IOMMUGroup: 14},
		{ID: "0000:03:00.0", Class: "0x020000", Vendor: "0x8086", Device: "0x125c", IOMMUGroup: 20},
	}
}

// passthroughFacts are healthy facts for the settings, with the mappings and pve3's devices.
func passthroughFacts(s GuardSettings) *Facts {
	f := namedVMFacts(s)
	f.Mappings = map[string]map[string]MappingEntry{
		"gpu": {"pve3": {Paths: []string{"0000:01:00"}, ID: "10de:1c03", IOMMUGroup: 14}},
		"nic": {"pve3": {Paths: []string{"0000:03:00.0"}, ID: "8086:125c", IOMMUGroup: 20}},
	}
	f.PCI = map[string][]PCIDevice{"pve3": pve3PCI()}
	return f
}

func setVM160(params map[string][]string) protocol.Change {
	return evmChange(OpConfigureVM, "pve3", "160", protocol.Approved{Method: "PUT", Path: setConfig.Path, Params: params})
}

// The table makes everything of the provider that touches a VM's configuration keys: the form of
// configure-vm, the permission of each key, the guard's list, and what delete may name (each set of
// hostpci0..hostpci3, never a drive).
func TestVMKeyTable(t *testing.T) {
	want := []string{"net0", "ipconfig0", "cores", "memory", "onboot", "machine", "hostpci0", "hostpci1", "hostpci2", "hostpci3"}
	if got := vmKeyNames(); !slices.Equal(got, want) {
		t.Fatalf("keys: %v", got)
	}
	if got := setExistingVMConfig.Form; !slices.Equal(got, append(slices.Clone(want), "tags", "delete", "digest")) {
		t.Errorf("configure-vm's form: %v", got)
	}
	for _, k := range append(slices.Clone(want), "delete") {
		if _, ok := ConfigParams[k]; !ok {
			t.Errorf("the permission catalog has no %s", k)
		}
		if !slices.Contains(existingVMParams, k) {
			t.Errorf("the guard does not let an existing VM's change send %s", k)
		}
	}
	for _, k := range []string{"hostpci0", "delete"} {
		ps := ConfigParams[k]
		if len(ps) != 2 || ps[0].Ref != AtPool || ps[0].Privs[0] != "VM.Config.HWType" || ps[1].Ref != AtMapping || ps[1].Privs[0] != "Mapping.Use" {
			t.Errorf("%s needs %+v", k, ps)
		}
	}
	if ps := ConfigParams["machine"]; len(ps) != 1 || ps[0].Privs[0] != "VM.Config.HWType" {
		t.Errorf("machine needs %+v", ps)
	}
	values := ConfigValues()
	if !slices.Equal(values["onboot"], []string{"0", "1"}) || !slices.Equal(values["machine"], []string{"pc", "q35"}) {
		t.Errorf("values: %v", values)
	}
	del := values["delete"]
	if len(del) != 15 || !slices.Contains(del, "hostpci0") || !slices.Contains(del, "hostpci0,hostpci1,hostpci2,hostpci3") ||
		!slices.Contains(del, "hostpci1,hostpci3") {
		t.Errorf("delete's values: %v", del)
	}
	for _, v := range del {
		for _, k := range strings.Split(v, ",") {
			if _, ok := hostpciIndex(k); !ok {
				t.Errorf("delete may name %s (%s)", k, v)
			}
		}
	}
}

// A declaration's devices are checked before anything is planned: by a mapping id, each once, at
// most four, and PCI Express only with a q35 machine.
func TestExistingVMSpecDevices(t *testing.T) {
	spec := func(rest string) error {
		_, err := existingVMSpec(evmDecl("k3s-a", "pve3", 160, true, rest).Spec)
		return err
	}
	if err := spec(`"machine":"q35","hostpci":{"devices":[` + gpuDevice + `]}`); err != nil {
		t.Fatal(err)
	}
	if err := spec(`"hostpci":{"devices":[]}`); err != nil {
		t.Fatal(err)
	}
	dev := func(m string) string { return `{"mapping":"` + m + `","pcie":false,"rombar":true,"xVga":false}` }
	for rest, want := range map[string]string{
		`"machine":"virt"`: `machine "virt" is not q35 or i440fx`,
		`"hostpci":{"devices":[` + dev("a") + `,` + dev("b") + `,` + dev("c") + `,` + dev("d") + `,` + dev("e") + `]}`: "at most 4",
		`"hostpci":{"devices":[` + dev("0000:01:00") + `]}`:                                                            "is not the id of a resource mapping",
		`"hostpci":{"devices":[` + dev("gpu") + `,` + dev("gpu") + `]}`:                                                "passed through twice",
		`"machine":"i440fx","hostpci":{"devices":[` + gpuDevice + `]}`:                                                 "needs machine q35",
	} {
		if err := spec(rest); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", rest, err, want)
		}
	}
}

// Machine types are compared by type: a version pinned, or written with its options, is the type.
func TestMachineType(t *testing.T) {
	for v, want := range map[string]string{"": MachineI440fx, "pc": MachineI440fx, "pc-i440fx-9.2+pve1": MachineI440fx, "q35": MachineQ35,
		"pc-q35-8.1": MachineQ35, "type=q35,viommu=intel": MachineQ35, "q35,viommu=virtio": MachineQ35, "virt": ""} {
		if got := machineType(v); got != want {
			t.Errorf("%q: %q, want %q", v, got, want)
		}
	}
}

// The settings name mappings strictly; the token holds Mapping.Use on each named one only, with a
// role of its own, and none when none is named.
func TestMappingSettingsAndGrants(t *testing.T) {
	base := strings.TrimSuffix(goodSettings, "}")
	s, err := ParseGuardSettings([]byte(base + `,"mappings":[{"id":"gpu"},{"id":"nvme-1"}]}`))
	if err != nil || len(s.Mappings) != 2 || !s.mapping("nvme-1") || s.mapping("nic") {
		t.Fatalf("%+v %v", s.Mappings, err)
	}
	for _, bad := range []string{`[{"id":"gpu"},{"id":"gpu"}]`, `[{"id":"0000:01:00"}]`, `[{"id":""}]`, `[{"id":"gpu","node":"pve3"}]`} {
		if _, err := ParseGuardSettings([]byte(base + `,"mappings":` + bad + `}`)); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	m := New().Manifest()
	for _, g := range Grants(m, namedVMSettings(AccessChange)) {
		if strings.HasPrefix(g.Path, "/mapping/") {
			t.Errorf("granted %s with no mapping named", g.Path)
		}
	}
	s = passthroughSettings()
	s.Mappings = append(s.Mappings, NamedMapping{ID: "nvme"})
	var mapping []Grant
	for _, g := range Grants(m, s) {
		if strings.HasPrefix(g.Path, "/mapping/") {
			mapping = append(mapping, g)
		}
	}
	if len(mapping) != 2 || mapping[0].Path != "/mapping/pci/gpu" || mapping[1].Path != "/mapping/pci/nvme" ||
		!slices.Equal(mapping[0].Privs, []string{"Mapping.Use"}) || !slices.Equal(mapping[0].Reasons["Mapping.Use"], []string{"configure-vm"}) ||
		role(s, "/mapping/pci/gpu") != RoleMapping {
		t.Fatalf("mapping grants: %+v", mapping)
	}
	c := ScriptConfig{Guard: s, TokenID: s.OperatingToken, TokenFile: "/x", GuardTokenID: "audit@pve!a", GuardTokenFile: "/y"}
	boot := Bootstrap(m, c)
	for _, want := range []string{"ensure_role MamelaLabMapping \"Mapping.Use\"", "pveum acl modify /mapping/pci/gpu --tokens '" + s.OperatingToken + "' --roles MamelaLabMapping",
		"pveum acl modify /mapping/pci/nvme --users"} {
		if !strings.Contains(boot, want) {
			t.Errorf("the bootstrap lacks %q", want)
		}
	}
	if strings.Count(boot, "ensure_role MamelaLabMapping") != 1 || strings.Contains(boot, "acl modify /mapping/pci --") {
		t.Errorf("the bootstrap's mapping grants:\n%s", boot)
	}
	if p := Permissions(m, c); !strings.Contains(p, "/mapping/pci/gpu (role MamelaLabMapping)") || !strings.Contains(p, "Mapping.Use is on each PCI resource mapping") {
		t.Errorf("permissions:\n%s", p)
	}
	// The guard holds the token to them: one more mapping is too much, one less too little.
	f := passthroughFacts(s)
	f.Permissions["/mapping/pci/nic"] = map[string]int{"Mapping.Use": 1}
	if fs := Check(s, m, f, nil); !blocks(fs, "PVE-0101", "/mapping/pci/nic Mapping.Use") {
		t.Errorf("a mapping not named: %+v", fs)
	}
	f = passthroughFacts(s)
	delete(f.Permissions, "/mapping/pci/nvme")
	if fs := Check(s, m, f, nil); !blocks(fs, "PVE-0102", "/mapping/pci/nvme Mapping.Use (for configure-vm)") {
		t.Errorf("a named mapping not granted: %+v", fs)
	}
}

// The guard passes a device only by a named mapping, when its node can give it alone: IOMMU on, its
// group its own (but its other functions), no other guest having it, and a q35 machine for PCI
// Express. The memory of a VM given one counts in full.
func TestPassthroughGuard(t *testing.T) {
	m := New().Manifest()
	s := passthroughSettings()
	attach := setVM160(map[string][]string{"machine": {"q35"}, "hostpci0": {"mapping=gpu,pcie=1"}, "digest": {"v"}})
	fs := Check(s, m, passthroughFacts(s), []protocol.Change{attach})
	if b := codes(fs, protocol.SeverityBlock); len(b) > 0 {
		t.Fatalf("passing the GPU through blocks: %+v", fs)
	}
	if !slices.ContainsFunc(fs, func(f protocol.Finding) bool {
		return f.Code == "PVE-0501" && f.Severity == protocol.SeverityOK && strings.Contains(f.Message, "mapping gpu, device 0000:01:00 on node pve3")
	}) {
		t.Errorf("no finding says the GPU passes: %+v", fs)
	}
	// VM 160 runs with 8192 MiB and uses 2048 now: given a device, all of it is pinned when it next
	// starts.
	used := passthroughFacts(s)
	used.Guests[3].MemUsedMiB = 2048
	if fs := Check(s, m, used, []protocol.Change{attach}); !slices.ContainsFunc(fs, func(f protocol.Finding) bool {
		return strings.Contains(f.Message, "on pve3 after the named guests' changes' 6144 MiB")
	}) {
		t.Errorf("the memory of a VM given a device: %+v", fs)
	}
	used.NamedNodes["pve3"] = Room{Online: true, MemAvailable: 8 << 30, DiskTotal: 1000 << 30}
	if fs := Check(s, m, used, []protocol.Change{attach}); !blocks(fs, "PVE-0201", "after the named guests' changes' 6144 MiB") {
		t.Errorf("not enough memory for a VM given a device: %+v", fs)
	}
	// Removing a device needs nothing of the node.
	detach := setVM160(map[string][]string{"delete": {"hostpci0"}, "digest": {"v"}})
	has := passthroughFacts(s)
	has.Guests[3].Machine, has.Guests[3].HostPCI = "q35", map[int]string{0: "mapping=gpu,pcie=1"}
	has.PCI["pve3"] = nil
	if fs := Check(s, m, has, []protocol.Change{detach}); len(codes(fs, protocol.SeverityBlock)) > 0 {
		t.Errorf("removing the GPU blocks: %+v", fs)
	}

	pcie := func(value string) protocol.Change {
		return setVM160(map[string][]string{"hostpci0": {value}, "digest": {"v"}})
	}
	for _, c := range []struct {
		name     string
		settings GuardSettings
		edit     func(f *Facts)
		change   protocol.Change
		code     string
		why      string
	}{
		{"IOMMU off", s, func(f *Facts) {
			for i := range f.PCI["pve3"] {
				f.PCI["pve3"][i].IOMMUGroup = -1
			}
		}, attach, "PVE-0504", "the IOMMU of node pve3 is off"},
		{"a shared IOMMU group", s, func(f *Facts) { f.PCI["pve3"][0].IOMMUGroup = 14 }, attach, "PVE-0505",
			"IOMMU group 14 of node pve3 also has 0000:00:14.0 (class 0x0c0330)"},
		{"in use by another guest, by the mapping", s, func(f *Facts) { f.Guests[4].HostPCI = map[int]string{0: "mapping=gpu"} }, attach, "PVE-0506",
			"guest 161 (neighbour, running) has it already (hostpci0 mapping=gpu)"},
		{"in use by another guest, by its address", s, func(f *Facts) { f.Guests[4].HostPCI = map[int]string{2: "01:00.1"} }, attach, "PVE-0506",
			"guest 161 (neighbour, running) has it already (hostpci2 01:00.1)"},
		{"in use by a stopped guest", s, func(f *Facts) {
			f.Guests[4].Status, f.Guests[4].HostPCI = "stopped", map[int]string{0: "0000:01:00,pcie=1"}
		}, attach, "PVE-0506", "guest 161 (neighbour, stopped)"},
		{"PCI Express on i440fx", s, nil, pcie("mapping=gpu,pcie=1"), "PVE-0507", "needs machine q35, and VM 160's is none (i440fx)"},
		{"PCI Express on a pinned i440fx", s, func(f *Facts) { f.Guests[3].Machine = "pc-i440fx-9.2" }, pcie("mapping=gpu,pcie=1"), "PVE-0507",
			"VM 160's is pc-i440fx-9.2"},
		{"a mapping not named", s, nil, pcie("mapping=nic"), "PVE-0501", "mapping nic is not named in [[provider.proxmox.guard.mappings]]"},
		{"no mapping named", namedVMSettings(AccessChange), nil, attach, "PVE-0501", "mapping gpu is not named"},
		{"by its address", s, nil, pcie("0000:01:00,pcie=1"), "PVE-0501", "only by a resource mapping"},
		{"with a ROM file", s, nil, pcie("mapping=gpu,romfile=vbios.bin"), "PVE-0501", "only by a resource mapping"},
		{"a mapping the cluster lacks", s, func(f *Facts) { delete(f.Mappings, "gpu") }, attach, "PVE-0502", "the cluster has no PCI resource mapping gpu"},
		{"a mapping without the node", s, func(f *Facts) { f.Mappings["gpu"] = map[string]MappingEntry{"pve1": {Paths: []string{"0000:01:00"}}} }, attach,
			"PVE-0502", "mapping gpu has no device on node pve3"},
		{"its device gone", s, func(f *Facts) { f.PCI["pve3"] = f.PCI["pve3"][:2] }, attach, "PVE-0503", "device 0000:01:00 of mapping gpu is not on node pve3"},
		{"another device in its slot", s, func(f *Facts) { f.PCI["pve3"][2].Device = "0x2484" }, attach, "PVE-0503",
			"is 10de:2484, and mapping gpu expects 10de:1c03"},
		{"replacing a device of a mapping not named", s, func(f *Facts) { f.Guests[3].HostPCI = map[int]string{0: "mapping=nic"} }, attach, "PVE-0501",
			"needs Mapping.Use on its mapping nic too"},
		{"removing a device passed by its address", s, func(f *Facts) { f.Guests[3].HostPCI = map[int]string{0: "0000:03:00.0"} }, detach, "PVE-0501",
			"only root may replace or remove a device passed by its address"},
		{"deleting a disk with a device", s, nil, setVM160(map[string][]string{"delete": {"hostpci0,scsi1"}, "digest": {"v"}}), "PVE-0304",
			`it deletes "scsi1" of VM 160`},
		{"a device beyond hostpci3", s, nil, setVM160(map[string][]string{"hostpci4": {"mapping=gpu"}, "digest": {"v"}}), "PVE-0304", "it sets hostpci4 of VM 160"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := passthroughFacts(c.settings)
			if c.edit != nil {
				c.edit(f)
			}
			if fs := Check(c.settings, m, f, []protocol.Change{c.change}); !blocks(fs, c.code, c.why) {
				t.Errorf("want %s to block with %q: %+v", c.code, c.why, fs)
			}
		})
	}
}

// gpuWorld is namedVMWorld with VM 160 Mamela's already (its marker and tag), mapping gpu on pve3,
// and pve3's devices.
func gpuWorld(s GuardSettings) *fakepve.Server {
	world := namedVMWorld()
	v := prodVM()
	v.Description, v.Tags = prodVM().Description+ExistingVMMarker("k3s-a")+"\n", "k3s;mamela-lab"
	world.Put(v)
	world.Mappings = map[string][]string{"gpu": {"node=pve3,path=0000:01:00,id=10de:1c03,iommugroup=14"},
		"nic": {"node=pve3,path=0000:03:00.0,id=8086:125c,iommugroup=20"}}
	var devices []fakepve.PCIDevice
	for _, d := range pve3PCI() {
		devices = append(devices, fakepve.PCIDevice(d))
	}
	world.PCI = map[string][]fakepve.PCIDevice{"pve3": devices}
	world.Permissions = passthroughFacts(s).Permissions
	return world
}

// A GPU is passed through to a running named VM by its mapping: one request with the digest (its
// machine type and the device), checked by the guard; Proxmox keeps both pending, which the
// observation says (its state and its health), and Mamela never restarts it: a person's reboot-vm
// applies them. Removing it from the declaration removes it the same way. Nothing else of the VM is
// touched.
func TestPassthroughAttachedAndDetached(t *testing.T) {
	s := passthroughSettings()
	world := gpuWorld(s)
	decl := evmDecl("k3s-a", "pve3", 160, true, `"machine":"q35","hostpci":{"devices":[`+gpuDevice+`]}`)
	in := protocol.ObserveParams{Resources: []protocol.Resource{decl}, Health: true}
	o := observe(t, world, in)["ProxmoxExistingVM k3s-a"]
	if !o.Owned || o.Health != nil {
		t.Fatalf("observed: %+v", o)
	}
	res := diffOf(t, world, decl, o)
	if len(res.Changes) != 1 || res.Changes[0].Op != OpConfigureVM || len(res.Changes[0].Requests) != 1 ||
		!sameParams(res.Changes[0].Requests[0].Params, map[string][]string{"machine": {"q35"}, "hostpci0": {"mapping=gpu,pcie=1"}, "digest": {o.Version}}) {
		t.Fatalf("attaching: %+v", res.Changes)
	}
	reasons := strings.Join(res.Changes[0].Reasons, "\n")
	for _, want := range []string{"machine i440fx -> q35", "hostpci0 (none) -> mapping=gpu,pcie=1",
		"Proxmox keeps the new machine type, PCI devices pending until the VM next starts", "mamela act reboot-vm"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("the reasons do not say %q:\n%s", want, reasons)
		}
	}
	before := guardRPC(t, world, s, protocol.GuardBefore, nil, res.Changes)
	if b := codes(before.Findings, protocol.SeverityBlock); len(b) > 0 {
		t.Fatalf("attaching blocks: %+v", before.Findings)
	}
	world.Sent = nil
	if err := applyLXC(t, world, res.Changes[0]); err != nil {
		t.Fatal(err)
	}
	if sent := world.SentTo(160); !slices.Equal(sent, []string{"PUT /nodes/pve3/qemu/160/config digest,hostpci0,machine"}) {
		t.Fatalf("sent %v", sent)
	}
	if after := guardRPC(t, world, s, protocol.GuardAfter, before.Baseline, nil); len(codes(after.Findings, protocol.SeverityBlock)) > 0 {
		t.Fatalf("after attaching: %+v", after.Findings)
	}
	v := world.VMs()[160]
	if !v.Running || v.Uptime != 86400 || len(v.HostPCI) > 0 || v.Machine != "" || v.Pending["hostpci0"] != "mapping=gpu,pcie=1" || v.Drives["scsi1"] != csiDisk {
		t.Fatalf("attached: %+v", v)
	}

	// Pending: in sync (the configuration says what it will be), and its health says so.
	o = observe(t, world, in)["ProxmoxExistingVM k3s-a"]
	if st := evmState(t, o); !slices.Equal(st.Pending, []string{"hostpci0", "machine"}) || st.Machine != "q35" || st.Hostpci["hostpci0"] != "mapping=gpu,pcie=1" {
		t.Fatalf("pending: %s", o.State)
	}
	if o.Health == nil || o.Health.State != protocol.HealthDegraded || len(o.Health.Reasons) != 1 || o.Health.Reasons[0].Code != "PVE-0601" ||
		!strings.Contains(o.Health.Reasons[0].Message, "hostpci0, machine") {
		t.Fatalf("health: %+v", o.Health)
	}
	if res := diffOf(t, world, decl, o); len(res.Changes) > 0 {
		t.Fatalf("pending is a difference: %+v", res.Changes)
	}
	// An older host (no health asked) gets none.
	if o := observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{decl}})["ProxmoxExistingVM k3s-a"]; o.Health != nil {
		t.Errorf("health without being asked: %+v", o.Health)
	}

	// A person restarts it (reboot-vm): what is pending applies.
	var prep protocol.PrepareResult
	rpc(t, world, protocol.MethodPrepare, protocol.PrepareParams{Op: OpReboot, Observed: o, Desired: &decl}, &prep)
	if len(prep.Change.Requests) != 1 || prep.Change.Requests[0].Path != rebootVM.Path ||
		!strings.Contains(strings.Join(prep.Change.Reasons, " "), "its pending configuration takes effect: hostpci0, machine") {
		t.Fatalf("reboot-vm: %+v", prep.Change)
	}
	if err := applyLXC(t, world, prep.Change); err != nil {
		t.Fatal(err)
	}
	if v := world.VMs()[160]; v.HostPCI[0] != "mapping=gpu,pcie=1" || v.Machine != "q35" || len(v.Pending) > 0 {
		t.Fatalf("restarted: %+v", v)
	}
	o = observe(t, world, in)["ProxmoxExistingVM k3s-a"]
	if st := evmState(t, o); len(st.Pending) > 0 || o.Health != nil {
		t.Fatalf("after the restart: %s %+v", o.State, o.Health)
	}
	if res := diffOf(t, world, decl, o); len(res.Changes) > 0 {
		t.Fatalf("not in sync: %+v", res.Changes)
	}

	// Removed from the declaration (an empty list): delete names only the device.
	none := evmDecl("k3s-a", "pve3", 160, true, `"machine":"q35","hostpci":{"devices":[]}`)
	o = observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{none}, Health: true})["ProxmoxExistingVM k3s-a"]
	res = diffOf(t, world, none, o)
	if len(res.Changes) != 1 || !sameParams(res.Changes[0].Requests[0].Params, map[string][]string{"delete": {"hostpci0"}, "digest": {o.Version}}) {
		t.Fatalf("detaching: %+v", res.Changes)
	}
	if g := guardRPC(t, world, s, protocol.GuardBefore, nil, res.Changes); len(codes(g.Findings, protocol.SeverityBlock)) > 0 {
		t.Fatalf("detaching blocks: %+v", g.Findings)
	}
	if err := applyLXC(t, world, res.Changes[0]); err != nil {
		t.Fatal(err)
	}
	o = observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{none}, Health: true})["ProxmoxExistingVM k3s-a"]
	if st := evmState(t, o); !slices.Equal(st.Pending, []string{"hostpci0"}) || len(st.Hostpci) > 0 || o.Health == nil {
		t.Fatalf("detached, pending: %s %+v", o.State, o.Health)
	}
	if res := diffOf(t, world, none, o); len(res.Changes) > 0 {
		t.Fatalf("a pending removal is a difference: %+v", res.Changes)
	}
	// Omitted: its devices are not managed, whatever it has.
	if res := diffOf(t, world, evmDecl("k3s-a", "pve3", 160, true, ""), o); len(res.Changes) > 0 {
		t.Fatalf("devices not declared: %+v", res.Changes)
	}
	for _, x := range world.SentTo(160) {
		if strings.Contains(x, "/status/shutdown") || strings.Contains(x, "/status/stop") || strings.Contains(x, "scsi") || strings.Contains(x, "ide2") {
			t.Errorf("sent %s", x)
		}
	}
	if sent := world.SentTo(161); len(sent) > 0 {
		t.Errorf("sent to the neighbour: %v", sent)
	}
}

// A device Mamela cannot change (passed by its address, or beyond hostpci3) is shown and denied:
// no request is made, and the plan says what a person does.
func TestUnmanageableDevicesAreDenied(t *testing.T) {
	s := passthroughSettings()
	decl := evmDecl("k3s-a", "pve3", 160, true, `"machine":"q35","hostpci":{"devices":[`+gpuDevice+`]}`)
	for name, c := range map[string]struct {
		hostpci map[int]string
		why     string
	}{
		"by its address":  {map[int]string{0: "0000:01:00,pcie=1,x-vga=1"}, "only root may change or remove it"},
		"beyond hostpci3": {map[int]string{0: "mapping=gpu,pcie=1", 5: "mapping=nic"}, "it has hostpci5 (mapping=nic), beyond the devices Mamela manages"},
		"with a ROM file": {map[int]string{0: "mapping=gpu,romfile=vbios.bin"}, "it has a ROM file (romfile)"},
	} {
		world := gpuWorld(s)
		v := world.VMs()[160]
		v.HostPCI, v.Machine = c.hostpci, "q35"
		world.Put(v)
		o := observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{decl}})["ProxmoxExistingVM k3s-a"]
		res := diffOf(t, world, decl, o)
		if len(res.Changes) != 1 || res.Changes[0].Op != OpUnmappedDevice || len(res.Changes[0].Requests) > 0 ||
			!strings.Contains(strings.Join(res.Changes[0].Reasons, " "), c.why) {
			t.Errorf("%s: %+v", name, res.Changes)
		}
	}
	if op, _ := New().Manifest().Operation(KindExistingVM, OpUnmappedDevice); op.Support != protocol.Unsupported {
		t.Errorf("%s is %s", OpUnmappedDevice, op.Support)
	}
}

// The fake refuses what Proxmox refuses a token that is not root: a device by its address. A
// stopped VM takes its devices at once (nothing pending).
func TestFakeHostPCI(t *testing.T) {
	world := gpuWorld(passthroughSettings())
	v := world.VMs()[160]
	v.Running = false
	world.Put(v)
	o := observe(t, world, protocol.ObserveParams{Resources: []protocol.Resource{evmDecl("k3s-a", "pve3", 160, true, "")}})["ProxmoxExistingVM k3s-a"]
	byAddress := setVM160(map[string][]string{"hostpci0": {"0000:01:00"}, "digest": {o.Version}})
	byAddress.Requests[0] = req(setExistingVMConfig, byAddress.Requests[0].Params)
	if err := applyLXC(t, world, byAddress); err == nil {
		t.Fatal("a device by its address is accepted")
	}
	decl := evmDecl("k3s-a", "pve3", 160, true, `"machine":"q35","hostpci":{"devices":[`+gpuDevice+`]}`)
	res := diffOf(t, world, decl, o)
	if len(res.Changes) != 1 || slices.ContainsFunc(res.Changes[0].Reasons, func(w string) bool { return strings.Contains(w, "pending") }) {
		t.Fatalf("a stopped VM: %+v", res.Changes)
	}
	if err := applyLXC(t, world, res.Changes[0]); err != nil {
		t.Fatal(err)
	}
	if v := world.VMs()[160]; v.HostPCI[0] != "mapping=gpu,pcie=1" || len(v.Pending) > 0 {
		t.Fatalf("a stopped VM's device: %+v", v)
	}
}

func TestPlannedPCIConflicts(t *testing.T) {
	s := passthroughSettings()
	f := passthroughFacts(s)
	attach := func(id string) protocol.Change {
		c := setVM160(map[string][]string{"machine": {"q35"}, "hostpci0": {"mapping=gpu,pcie=1"}})
		c.IDs["vmid"] = id
		return c
	}
	if fs := checkPassthrough(s, f, []protocol.Change{attach("160"), attach("161")}); !blocks(fs, "PVE-0506", "160") {
		t.Errorf("shared device in one plan: %+v", fs)
	}
	f.Guests[3].Machine = "q35"
	f.Guests[3].HostPCI = map[int]string{0: "mapping=gpu,pcie=1"}
	change := setVM160(map[string][]string{"machine": {"pc"}})
	if fs := checkPassthrough(s, f, []protocol.Change{change}); !blocks(fs, "PVE-0507", "hostpci0") {
		t.Errorf("kept PCIe device on i440fx: %+v", fs)
	}
	change.Requests[0].Params["delete"] = []string{"hostpci0"}
	if fs := checkPassthrough(s, f, []protocol.Change{change}); len(codes(fs, protocol.SeverityBlock)) > 0 {
		t.Errorf("removed PCIe device: %+v", fs)
	}
}

func TestStableUnsupportedSlot(t *testing.T) {
	for range 100 {
		_, _, _, reason := hostpciChanges(nil, map[string]string{"hostpci5": "mapping=b", "hostpci4": "mapping=a"})
		if !strings.Contains(reason, "hostpci4") {
			t.Fatal(reason)
		}
	}
}

// GET /config has the next boot's values. A running neighbour still owns
// the old slot until it restarts, including slots beyond Mamela's range.
func TestPassthroughPendingConflicts(t *testing.T) {
	s := passthroughSettings()
	attach := setVM160(map[string][]string{"machine": {"q35"}, "hostpci0": {"mapping=gpu,pcie=1"}, "digest": {"v"}})
	for _, tc := range []struct{ name, current, next string }{
		{"pending removal", "mapping=gpu", ""},
		{"pending replacement", "0000:01:00.1", "mapping=nic"},
		{"pending assignment", "mapping=nic", "mapping=gpu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := gpuWorld(s)
			n := world.VMs()[161]
			n.HostPCI = map[int]string{5: tc.current}
			n.Pending = map[string]string{"hostpci5": tc.next}
			world.Put(n)
			before := guardRPC(t, world, s, protocol.GuardBefore, nil, []protocol.Change{attach})
			if !blocks(before.Findings, "PVE-0506", "guest 161") {
				t.Fatalf("pending conflict missed: %+v", before.Findings)
			}
			n.HostPCI = nil
			n.Pending = nil
			world.Put(n)
			before = guardRPC(t, world, s, protocol.GuardBefore, nil, []protocol.Change{attach})
			if b := codes(before.Findings, protocol.SeverityBlock); len(b) > 0 {
				t.Fatalf("released slot still blocked: %+v", b)
			}
		})
	}
}

// Different mapping names can select the same physical slot.
func TestPassthroughRetainedAlias(t *testing.T) {
	s := passthroughSettings()
	f := passthroughFacts(s)
	f.Mappings["alias"] = f.Mappings["gpu"]
	f.Guests[3].HostPCI = map[int]string{0: "mapping=alias"}
	attach := setVM160(map[string][]string{"hostpci1": {"mapping=gpu"}})
	if fs := checkPassthrough(s, f, []protocol.Change{attach}); !blocks(fs, "PVE-0506", "hostpci0") {
		t.Fatalf("kept alias not checked: %+v", fs)
	}
	attach.Requests[0].Params["delete"] = []string{"hostpci0"}
	s.Mappings = append(s.Mappings, NamedMapping{ID: "alias"})
	if fs := checkPassthrough(s, f, []protocol.Change{attach}); len(codes(fs, protocol.SeverityBlock)) > 0 {
		t.Fatalf("moving a device in one request: %+v", fs)
	}
}

// A mapping may have several candidate entries for a single node.
// Checking only the last one leaves the others unchecked.
func TestPassthroughAmbiguousMapping(t *testing.T) {
	s := passthroughSettings()
	world := gpuWorld(s)
	world.Mappings["gpu"] = append(world.Mappings["nic"], world.Mappings["gpu"]...)
	attach := setVM160(map[string][]string{"machine": {"q35"}, "hostpci0": {"mapping=gpu,pcie=1"}, "digest": {"v"}})
	before := guardRPC(t, world, s, protocol.GuardBefore, nil, []protocol.Change{attach})
	if !blocks(before.Findings, "PVE-0502", "multiple entries") {
		t.Fatalf("ambiguous mapping accepted: %+v", before.Findings)
	}
}
