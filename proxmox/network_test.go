package proxmox

import (
	"github.com/ieyoukan/mamela/provider/protocol"
	"slices"
	"strings"
	"testing"
)

const (
	ctNet    = "name=eth0,bridge=vmbr0,firewall=1,gw=192.0.2.1,hwaddr=02:00:00:00:00:01,ip=192.0.2.7/24,ip6=2001:db8::a/64,type=veth,tag=12"
	vmNet    = "virtio=02:00:00:00:00:02,bridge=vmbr0,firewall=0"
	cloudNet = "ip=192.0.2.7/24,gw=192.0.2.1,ip6=auto"
	wantIP   = "192.0.2.8/24 via 192.0.2.1"
)

func TestNetworkConfig(t *testing.T) {
	for _, bad := range []string{"dhcp,ip=x", "192.0.2.0/24 via 192.0.2.1", "192.0.2.2/24 via 192.0.2.2", "192.0.2.1/24 via 192.0.3.1", "192.0.2.255/24 via 192.0.2.1", "192.0.2.3/24 via 192.0.2.255", "127.0.0.1/24 via 127.0.0.2", "::/64 via ::1", "site:test.ipv4"} {
		if validNetwork(true, "vmbr0", bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if validNetwork(false, "vmbr0", wantIP) == nil || validNetwork(true, "vmbr0,tag=20", wantIP) == nil {
		t.Fatal("accepted unsafe bridge")
	}
	for _, bad := range []string{"", ctNet + ",ip=dhcp", ctNet + ",bare", ctNet + ",bogus=;k"} {
		if _, err := networkParams(false, bad, "", "vmbr0", wantIP); err == nil {
			t.Fatal("ambiguous net0")
		}
	}
	if _, err := networkParams(true, vmNet, "", "vmbr0", wantIP); err == nil {
		t.Fatal("created missing cloud-init interface")
	}
	p, err := networkParams(true, vmNet, cloudNet, "vmbr0", wantIP)
	if err != nil || len(p) != 1 || !vmConfigHas(vmConfig{IPConfig0: strings.Replace(cloudNet, ".7/", ".8/", 1)}, p) || vmConfigHas(vmConfig{IPConfig0: cloudNet}, p) {
		t.Fatalf("unexpected VM replay: %v %v", p, err)
	}
	p, err = networkParams(false, ctNet, "", "vmbr0", wantIP)
	if err != nil || len(p) != 1 || !configHas(ctConfig{Net0: strings.Replace(ctNet, ".7/", ".8/", 1)}, p) || configHas(ctConfig{Net0: ctNet}, p) {
		t.Fatalf("unexpected LXC replay: %v %v", p, err)
	}
	if again, err := networkParams(false, first(p["net0"]), "", "vmbr0", wantIP); err != nil || len(again) != 0 {
		t.Fatalf("not converged: %v %v", again, err)
	}
	p, err = networkParams(false, ctNet, "", "vmbr0", "dhcp")
	if err != nil || strings.Contains(first(p["net0"]), "gw=") || !strings.Contains(first(p["net0"]), "ip=dhcp") {
		t.Fatal(p, err)
	}
	p, err = networkParams(true, vmNet, "", "vmbr1", "")
	if err != nil || !networkMatches(first(p["net0"]), strings.Replace(vmNet, "vmbr0", "vmbr1", 1)) {
		t.Fatal(p, err)
	}
}

func TestGuardGuestNetworks(t *testing.T) {
	s := namedSettings(AccessChange)
	n := &s.Named[0]
	n.AllowNetwork = true
	n.IPv4 = wantIP
	f := namedFacts(s)
	guest := &f.Guests[slices.IndexFunc(f.Guests, func(g Guest) bool { return g.VMID == 150 })]
	guest.Net0 = ctNet
	params, err := networkParams(false, ctNet, "", s.Bridge, wantIP)
	if err != nil {
		t.Fatal(err)
	}
	params["digest"] = []string{guest.ConfigDigest}
	c := namedChange(OpConfigureLXC, n.Node, "150", req(setLXCConfig, params))
	c.Precondition = guest.ConfigDigest
	check := func(want string) {
		t.Helper()
		got := codes(Check(s, New().Manifest(), f, []protocol.Change{c}), protocol.SeverityBlock)
		if want == "" && len(got) != 0 || want != "" && !slices.Contains(got, want) {
			t.Fatalf("expected %q, got %v", want, got)
		}
	}
	check("")
	n.AllowNetwork = false
	check("PVE-0701")
	n.AllowNetwork = true
	guest.Status = "running"
	check("PVE-0701")
	if networkReady("running", guest.ConfigDigest, c, c.Requests[0]) == nil {
		t.Error("did not recheck stopped state")
	}
	guest.Status = "stopped"
	saved := c.Requests[0].Params["net0"][0]
	for _, tamper := range []string{strings.Replace(saved, "firewall=1", "firewall=0", 1), saved + ",ip=dhcp", strings.Replace(saved, "vmbr0", "vmbr9", 1), strings.Replace(saved, "tag=12", "tag=11", 1)} {
		c.Requests[0].Params["net0"][0] = tamper
		check("PVE-0701")
	}
	c.Requests[0].Params["net0"][0] = saved
	c.Precondition = "stale"
	check("PVE-0701")
	c.Precondition = guest.ConfigDigest
	f.Guests = append(f.Guests, Guest{VMID: 155, Type: "qemu", IPConfig0: "ip=192.0.2.8/24"})
	check("PVE-0306")
}

func TestGuardVMNetwork(t *testing.T) {
	s := namedVMSettings(AccessChange)
	s.Named[0].AllowNetwork = true
	s.Named[0].IPv4 = wantIP
	g := Guest{VMID: 160, Type: "qemu", Node: "pve3", Status: "stopped", ConfigDigest: "v", Net0: vmNet, IPConfig0: cloudNet}
	params, err := networkParams(true, vmNet, cloudNet, s.Bridge, wantIP)
	if err != nil {
		t.Fatal(err)
	}
	params["digest"] = []string{"v"}
	c := setVM160(params)
	c.Precondition = "v"
	if errs := checkGuestNetworks(s, []Guest{g}, []protocol.Change{c}); len(errs) != 0 {
		t.Fatal(errs)
	}
	g.IPConfig0 = ""
	if errs := checkGuestNetworks(s, []Guest{g}, []protocol.Change{c}); len(errs) == 0 {
		t.Fatal("allowed missing cloud-init profile")
	}
}

func TestNetworkDeferredBoot(t *testing.T) {
	size := int64(32)
	node := "pve3"
	resource := protocol.Resource{ID: "ProxmoxExistingVM web"}
	o := protocol.Observed{IDs: ids(node, 160), Version: "v"}
	v := ExistingVMSpec{Node: node, VMID: 160, Named: true, Tag: "lab", Pool: "lab", DiskGib: &size, Bridge: "vmbr1", Power: "running"}
	ct := LXCSpec{Node: node, VMID: 160, Named: true, Tag: "lab", Pool: "lab", RootfsGib: &size, Bridge: "vmbr1", Power: "running"}
	for _, tt := range []struct {
		disk   int64
		bridge string
		vm, ct protocol.Op
	}{{16, "vmbr0", OpGrow, OpGrowLXC}, {32, "vmbr0", OpConfigureVM, OpConfigureLXC}, {32, "vmbr1", OpStart, OpStartLXC}} {
		net := func(n string) string { return strings.Replace(n, "vmbr0", tt.bridge, 1) }
		a := existingVMChanges(resource, v, o, ExistingVMState{Tagged: true, DiskGiB: tt.disk, Net0: net(vmNet)}, false)
		b := lxcChanges(protocol.Resource{ID: "ProxmoxLXC web"}, ct, o, LXCState{Tagged: true, RootfsGiB: tt.disk, Net0: net(ctNet)}, false)
		if len(a) != 1 || a[0].Op != tt.vm || len(b) != 1 || b[0].Op != tt.ct {
			t.Fatalf("step %+v: VM %+v, LXC %+v", tt, a, b)
		}
	}
}

func TestBridgeOnlyIPConflict(t *testing.T) {
	vm := Guest{VMID: 160, Type: "qemu", IPConfig0: cloudNet, Net0: strings.Replace(vmNet, "vmbr0", "vmbr1", 1)}
	ct := Guest{VMID: 170, Type: "lxc", Net0: ctNet}
	c := setVM160(map[string][]string{"net0": {vmNet}})
	if got := checkStaticAddresses(settings, []Guest{vm, ct}, []protocol.Change{c}); len(got) != 1 || got[0].Code != "PVE-0306" {
		t.Fatalf("bridge-only conflict: %+v", got)
	}
}

func TestMixedNetworkGrants(t *testing.T) {
	s := namedVMSettings(AccessChange)
	s.Named[0].AllowNetwork = true
	other := s.Named[0]
	other.VMID++
	other.IPv4 = wantIP
	s.Named = append(s.Named, other)
	m := New().Manifest()
	a, _ := NamedPrivileges(m, s.Named[0])
	b, _ := NamedPrivileges(m, s.Named[1])
	if !slices.Contains(a, "VM.Config.Network") || slices.Contains(a, "VM.Config.Cloudinit") || !slices.Contains(b, "VM.Config.Cloudinit") || role(s, s.Named[0].path()) == role(s, s.Named[1].path()) {
		t.Fatalf("not isolated: %v %v", a, b)
	}
}

func TestPrimaryNetworkLifecycle(t *testing.T) {
	for _, vm := range []bool{false, true} {
		name := "lxc"
		if vm {
			name = "vm"
		}
		t.Run(name, func(t *testing.T) {
			world := namedWorld()
			s := namedSettings(AccessChange)
			field := `"bridge":"vmbr0","ipv4":"` + wantIP + `"`
			decl := namedDecl("named", "pve2", 150, field)
			if vm {
				world = namedVMWorld()
				s = namedVMSettings(AccessChange)
				decl = evmDecl("k3s-a", "pve3", 160, true, field)
			}
			n := &s.Named[0]
			n.AllowNetwork = true
			n.IPv4 = wantIP
			world.Permissions = namedFacts(s).Permissions
			v := world.VMs()[n.VMID]
			v.Running = false
			v.Tags = s.Tag
			v.Description = LXCMarker("named")
			v.Net0 = ctNet
			if vm {
				v.Description = ExistingVMMarker("k3s-a")
				v.Net0 = vmNet
				v.IPConfig0 = cloudNet
			}
			world.Put(v)
			diff := func() []protocol.Change {
				in := protocol.ObserveParams{Resources: []protocol.Resource{decl}}
				o := observe(t, world, in)[decl.ID]
				if !o.Owned {
					t.Fatalf("ownership: %+v", o)
				}
				var result protocol.DiffResult
				rpc(t, world, protocol.MethodDiff, protocol.DiffParams{Desired: in.Resources, Observed: []protocol.Observed{o}}, &result)
				return result.Changes
			}
			changes := diff()
			if len(changes) != 1 || len(changes[0].Requests) != 1 || !touchesNetwork(changes[0].Requests[0].Params) {
				t.Fatalf("wanted primary network change: %+v", changes)
			}
			before := guardRPC(t, world, s, protocol.GuardBefore, nil, changes)
			if got := codes(before.Findings, protocol.SeverityBlock); len(got) != 0 {
				t.Fatalf("guard: %v", got)
			}
			c := changes[0]
			v.Running = true
			world.Put(v)
			if err := applyLXC(t, world, c); err == nil {
				t.Fatal("changed a running guest after guard")
			}
			v.Running = false
			v.Serial++
			world.Put(v)
			if err := applyLXC(t, world, c); err == nil {
				t.Fatal("stale request was sent")
			}
			changes = diff()
			c = changes[0]
			before = guardRPC(t, world, s, protocol.GuardBefore, nil, changes)
			if got := codes(before.Findings, protocol.SeverityBlock); len(got) != 0 {
				t.Fatal(got)
			}
			if err := applyLXC(t, world, c); err != nil {
				t.Fatal(err)
			}
			if got := lookupLXC(t, world, c); got != protocol.LookupDone {
				t.Fatal(got)
			}
			if got := diff(); len(got) != 0 {
				t.Fatalf("did not converge: %+v", got)
			}
			if after := guardRPC(t, world, s, protocol.GuardAfter, before.Baseline, nil); len(codes(after.Findings, protocol.SeverityBlock)) != 0 {
				t.Fatal(after.Findings)
			}
			if replay := guardRPC(t, world, s, protocol.GuardBefore, nil, changes); !slices.Contains(codes(replay.Findings, protocol.SeverityBlock), "PVE-0701") {
				t.Error("stale plan accepted")
			}
		})
	}
}
