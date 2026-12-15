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
