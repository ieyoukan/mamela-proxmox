package proxmox

import (
	"errors"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ieyoukan/mamela/provider/protocol"
)

const opUnsafeNetwork protocol.Op = "unsupported-primary-network"
const networkHint = "manage an existing unambiguous net0 only; preserve its MAC, firewall, VLAN and IPv6, and use an existing ipconfig0 for a VM"

var bridgeName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,14}$`)

// A single validated string also allows a host-bound, non-secret IPv4 profile.
// Neither a raw PVE form nor device options can come from the declaration.
func ipv4Profile(raw string) (string, string, error) {
	if raw == "dhcp" {
		return raw, "", nil
	}
	address, gateway, via := strings.Cut(raw, " via ")
	p, err := netip.ParsePrefix(address)
	invalid := errors.New("ipv4 must be dhcp or an IPv4 host CIDR via a distinct gateway on the same subnet")
	if !via || err != nil || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() || p.Bits() < 1 || p.Bits() > 30 {
		return "", "", invalid
	}
	gw, err := netip.ParseAddr(gateway)
	if err != nil || !gw.Is4() || !gw.IsGlobalUnicast() || gw == p.Addr() || !p.Contains(gw) {
		return "", "", invalid
	}
	for _, ip := range []netip.Addr{gw, p.Addr()} {
		if ip == p.Masked().Addr() || !p.Contains(ip.Next()) {
			return "", "", invalid
		}
	}
	return address, gateway, nil
}

func validNetwork(named bool, bridge, ipv4 string) error {
	if bridge == "" && ipv4 == "" {
		return nil
	}
	if !named || !bridgeName.MatchString(bridge) {
		return errors.New("network management requires a named guest and a simple bridge name")
	}
	if ipv4 != "" {
		_, _, err := ipv4Profile(ipv4)
		return err
	}
	return nil
}

// Reject duplicates, bare flags and whitespace. Re-emit every unowned member
// byte for byte, including firewall, VLAN, MAC, IPv6 and bandwidth limits.
func options(raw string) (map[string]string, error) {
	out := map[string]string{}
	if raw == "" {
		return nil, errors.New("missing network device or address configuration")
	}
	for item := range strings.SplitSeq(raw, ",") {
		key, v, ok := strings.Cut(item, "=")
		if !ok || key == "" || v == "" || out[key] != "" || strings.ContainsAny(item, " \t\r\n;") || strings.Contains(v, "=") {
			return nil, errors.New("ambiguous network configuration")
		}
		out[key] = v
	}
	return out, nil
}

func networkMatches(have, want string) bool {
	a, e1 := options(have)
	b, e2 := options(want)
	return e1 == nil && e2 == nil && maps.Equal(a, b)
}

func writeOptions(values map[string]string) string {
	var fields []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		fields = append(fields, k+"="+values[k])
	}
	return strings.Join(fields, ",")
}

// networkParams overlays the declared bridge and optional IPv4 on the observed
// primary interface. It never adds a device or a cloud-init drive.
func networkParams(vm bool, net0, cloud, bridge, ipv4 string) (map[string][]string, error) {
	params := map[string][]string{}
	if bridge == "" && ipv4 == "" {
		return params, nil
	}
	if err := validNetwork(true, bridge, ipv4); err != nil {
		return nil, err
	}
	nic, err := options(net0)
	if err != nil {
		return nil, err
	}
	if nic["bridge"] == "" || (vm && nic["virtio"] == "" && nic["e1000"] == "" && nic["vmxnet3"] == "") || (!vm && (nic["name"] == "" || nic["hwaddr"] == "")) {
		return nil, errors.New("net0 requires a bridge and an existing interface with a MAC")
	}
	nic["bridge"] = bridge
	if ipv4 != "" {
		target := nic
		if vm {
			target, err = options(cloud)
			if err != nil || target["ip"] == "" {
				return nil, errors.New("VM has no usable cloud-init ipconfig0")
			}
		}
		ip, gw, err := ipv4Profile(ipv4)
		if err != nil {
			return nil, err
		}
		target["ip"] = ip
		if gw == "" {
			delete(target, "gw")
		} else {
			target["gw"] = gw
		}
		if vm && !networkMatches(cloud, writeOptions(target)) {
			params["ipconfig0"] = []string{writeOptions(target)}
		}
	}
	if !networkMatches(net0, writeOptions(nic)) {
		params["net0"] = []string{writeOptions(nic)}
	}
	return params, nil
}

func touchesNetwork(p map[string][]string) bool {
	_, n := p["net0"]
	_, i := p["ipconfig0"]
	return n || i
}

func networkReady(status, version string, ch protocol.Change, a protocol.Approved) error {
	if !touchesNetwork(a.Params) {
		return nil
	}
	if status != "stopped" || version == "" || ch.Precondition != version || !slices.Equal(a.Params["digest"], []string{version}) {
		return errors.New("PVE-0701: primary network edits require the same stopped guest and configuration digest; observe and plan again")
	}
	return nil
}

// A declaration alone cannot authorize changing connectivity. The operator
// allows an exact IPv4 profile per named guest and the guard's bridge only.
// Rebuild the entire permitted form from a fresh audit read.
func checkGuestNetworks(s GuardSettings, guests []Guest, changes []protocol.Change) []protocol.Finding {
	var out []protocol.Finding
	for _, ch := range changes {
		for _, a := range ch.Requests {
			if !touchesNetwork(a.Params) || (a.Path != setLXCConfig.Path && a.Path != setConfig.Path) {
				continue
			}
			id, _ := strconv.ParseInt(ch.IDs["vmid"], 10, 64)
			n, named := s.named(id)
			i := slices.IndexFunc(guests, func(g Guest) bool { return g.VMID == id })
			block := func(msg string) {
				out = append(out, finding("PVE-0701", protocol.SeverityBlock, "%s: %s; review the named guest network settings and plan while stopped", ch.Resource, msg))
			}
			if !named || n.Access != AccessChange || !n.AllowNetwork || i < 0 || ch.Kind != namedKind(n.Type) || n.Node != ch.IDs["node"] {
				block("network edits are not enabled on this named guest")
				continue
			}
			g := guests[i]
			vm := n.Type == "qemu"
			if g.Type != n.Type || g.Node != n.Node || !s.isNamed(g) || (vm && (ch.Op != OpConfigureVM || a.Path != setConfig.Path)) || (!vm && (ch.Op != OpConfigureLXC || a.Path != setLXCConfig.Path)) {
				block("unexpected target or operation")
				continue
			}
			if err := networkReady(g.Status, g.ConfigDigest, ch, a); err != nil {
				block(err.Error())
				continue
			}
			expected, err := networkParams(vm, g.Net0, g.IPConfig0, s.Bridge, n.IPv4)
			if err != nil || !slices.Equal(expected["net0"], a.Params["net0"]) || !slices.Equal(expected["ipconfig0"], a.Params["ipconfig0"]) || len(expected) == 0 {
				block("network form differs from the operator's bridge, IPv4 profile or preserved options")
			}
		}
	}
	return out
}

func networkReason(vm bool) string {
	if vm {
		return "update net0 bridge or cloud-init ipconfig0 on the stopped VM; check guest networking after boot"
	}
	return "update net0 bridge or IPv4 on the stopped container; verify connectivity after boot"
}

func reserveIP(assigned map[netip.Addr]int64, raw string, id int64) {
	fields, err := options(raw)
	if err != nil {
		return
	}
	p, err := netip.ParsePrefix(fields["ip"])
	if err != nil || !p.Addr().Is4() {
		return
	}
	ip := p.Addr()
	if old, ok := assigned[ip]; ok && old != id {
		assigned[ip] = -1
		return
	}
	assigned[ip] = id
}

func networkConflicts(assigned map[netip.Addr]int64, guests []Guest, ch protocol.Change) []protocol.Finding {
	var out []protocol.Finding
	for _, a := range ch.Requests {
		if a.Path != setLXCConfig.Path && a.Path != setConfig.Path {
			continue
		}
		key := "net0"
		if a.Path == setConfig.Path {
			key = "ipconfig0"
		}
		id, _ := strconv.ParseInt(ch.IDs["vmid"], 10, 64)
		var raw string
		switch {
		case len(a.Params[key]) == 1:
			raw = first(a.Params[key])
		case a.Path == setConfig.Path && len(a.Params["net0"]) == 1:
			// A bridge-only move exposes the unchanged cloud-init address to another LAN.
			for _, g := range guests {
				if g.VMID == id {
					raw = g.IPConfig0
					break
				}
			}
		default:
			continue
		}
		opt, err := options(raw)
		if err != nil {
			continue
		}
		p, err := netip.ParsePrefix(opt["ip"])
		if err != nil {
			continue
		}
		if old, ok := assigned[p.Addr()]; ok && old != id {
			out = append(out, finding("PVE-0306", protocol.SeverityBlock, "%s: primary IPv4 is already assigned; choose a free address", ch.Resource))
		}
		reserveIP(assigned, raw, id)
	}
	return out
}
