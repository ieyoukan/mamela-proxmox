package proxmox

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/ieyoukan/mamela/provider/kit"
	"github.com/ieyoukan/mamela/provider/protocol"
)

// The guard (ADR 0006 of Mamela) is the provider's safety check around every apply on a shared
// cluster that also runs guests Mamela must never touch. Mamela calls it before (with the changes)
// and after (with the baseline it returned before), sends it only the reads declared in the
// manifest, with the guard's own token: a read-only audit token that sees the whole cluster.
//
// Before, it checks the cluster (quorum, nodes), the operating token (its permissions are exactly
// the grants this provider needs: no more, no less), the room the changes need (memory, storage),
// the boundary (no foreign guest in the pool or the VMID range, the number of VMs, the named
// guests where they are named) and the changes themselves (each stays inside the boundary the
// operator set, whatever the declaration says), and it records every guest outside the boundary.
// After, it checks that those guests are unchanged.
//
// The boundary is the pool and the VMID range on the node, and the guests the operator names one
// by one (Named): existing guests elsewhere (another node, no pool, a VMID out of the range) that
// Mamela may adopt where they are, without widening the boundary to their neighbours.
//
// A PCI device passed through to a VM is the host's, given away: the guard lets a change pass one
// only by a resource mapping of the cluster the operator names (Mappings), and only when the node
// can give it alone (PVE-05xx: its IOMMU on, its IOMMU group its own, no other guest having it).

// GuardSettings are the operator's settings ([provider.proxmox.guard] in mamela.providers.toml):
// the lab boundary and the safety thresholds. They are not secret.
type GuardSettings struct {
	Node         string `json:"node"`
	Pool         string `json:"pool"`
	VMIDMin      int64  `json:"vmid_min"`
	VMIDMax      int64  `json:"vmid_max"`
	Tag          string `json:"tag"`
	DiskStorage  string `json:"disk_storage"`
	ImageStorage string `json:"image_storage"`
	Bridge       string `json:"bridge"`
	// OperatingToken is the token ID of the provider's API (token_id of [provider.proxmox]); the
	// guard reads its permissions with the audit token.
	OperatingToken string `json:"operating_token"`
	MaxVMs         int64  `json:"max_vms"`
	// MinHostMemAvailableMiB is the memory that must remain available on the node after the
	// changes; MaxStorageUsedPercent the most the disk storage may be used after them.
	MinHostMemAvailableMiB int64 `json:"min_host_mem_available_mib"`
	MaxStorageUsedPercent  int64 `json:"max_storage_used_percent"`
	// Named are existing guests the operator adds to the boundary one by one
	// ([[provider.proxmox.guard.named]]): outside the pool and the VMID range, each is inside only
	// where it is named (its node and type), and the operating token reaches only its /vms/<vmid>.
	Named []NamedGuest `json:"named,omitempty"`
	// Mappings are the PCI resource mappings of the cluster that Mamela may pass through to the VMs
	// inside the boundary ([[provider.proxmox.guard.mappings]]): the operating token holds
	// Mapping.Use on each one's /mapping/pci/<id> only, and the guard blocks any other.
	Mappings []NamedMapping `json:"mappings,omitempty"`
}

// NamedMapping is one PCI resource mapping of the cluster (Datacenter > Resource Mappings > PCI
// Devices) named for Mamela: a person makes it, as root (it names the host's devices, node by
// node); Mamela never makes, changes or removes one.
type NamedMapping struct {
	ID string `json:"id"`
}

// NamedGuest is one existing guest named into the boundary: a guest a person made, outside the pool
// and the VMID range, that Mamela may adopt where it is. It is never moved into the pool.
type NamedGuest struct {
	AllowNetwork bool   `json:"allow_network,omitempty"`
	IPv4         string `json:"ipv4,omitempty"`
	Node         string `json:"node"`
	VMID         int64  `json:"vmid"`
	Type         string `json:"type"` // lxc (a ProxmoxLXC) or qemu (a ProxmoxExistingVM)
	// Access is what the operating token may do to it, a person's decision made in two steps:
	// AccessObserve (VM.Audit: Mamela sees it, plans and previews, and changes nothing), then
	// AccessChange (also what adopting and changing it need). The bootstrap script grants exactly
	// that on /vms/<vmid>, and the guard holds the token to it.
	Access string `json:"access"`
}

// The steps of a named guest's access.
const (
	AccessObserve = "observe"
	AccessChange  = "change"
)

// path is the ACL path of a named guest: the only place the operating token holds anything for it.
func (n NamedGuest) path() string { return "/vms/" + strconv.FormatInt(n.VMID, 10) }

// ParseGuardSettings reads the settings strictly and checks them.
func ParseGuardSettings(b []byte) (GuardSettings, error) {
	var s GuardSettings
	if len(b) == 0 {
		return s, errors.New("the guard has no settings: add [provider.proxmox.guard] to mamela.providers.toml")
	}
	if err := json.Unmarshal(b, &s, json.RejectUnknownMembers(true)); err != nil {
		return s, fmt.Errorf("[provider.proxmox.guard]: %w", err)
	}
	switch {
	case s.Node == "" || s.Pool == "" || s.Tag == "" || s.DiskStorage == "" || s.ImageStorage == "" || s.Bridge == "":
		return s, errors.New("[provider.proxmox.guard]: node, pool, tag, disk_storage, image_storage and bridge are required")
	case !strings.Contains(s.OperatingToken, "!"):
		return s, errors.New("[provider.proxmox.guard]: operating_token must be the operating token's ID (user@realm!name)")
	case s.VMIDMin < 100 || s.VMIDMax < s.VMIDMin || s.VMIDMax > 999999999:
		return s, fmt.Errorf("[provider.proxmox.guard]: VMID range %d..%d is not a Proxmox VMID range", s.VMIDMin, s.VMIDMax)
	case s.MaxVMs < 1 || s.MinHostMemAvailableMiB < 0 || s.MaxStorageUsedPercent < 1 || s.MaxStorageUsedPercent > 100:
		return s, errors.New("[provider.proxmox.guard]: max_vms (1 or more), min_host_mem_available_mib and max_storage_used_percent (1 to 100) are required")
	}
	seen := map[int64]bool{}
	for _, n := range s.Named {
		where := fmt.Sprintf("[[provider.proxmox.guard.named]] vmid %d", n.VMID)
		switch {
		case n.Node == "":
			return s, fmt.Errorf("%s: node is required (the node the guest is on)", where)
		case n.VMID < 100 || n.VMID > 999999999:
			return s, fmt.Errorf("%s: not a Proxmox VMID", where)
		case seen[n.VMID]:
			return s, fmt.Errorf("%s: named twice; name each guest once", where)
		case s.inRange(n.VMID):
			return s, fmt.Errorf("%s: it is in the VMID range %d..%d, which is inside the boundary by its pool: put the guest in pool %s "+
				"instead of naming it (name only guests outside the range)", where, s.VMIDMin, s.VMIDMax, s.Pool)
		case n.Type != "lxc" && n.Type != "qemu":
			return s, fmt.Errorf("%s: type %q is not lxc (a container, declared with Proxmox.named_lxc) or qemu (a VM, declared with "+
				"Proxmox.named_vm)", where, n.Type)
		case n.Access != AccessObserve && n.Access != AccessChange:
			return s, fmt.Errorf("%s: access %q is not %q (VM.Audit only: Mamela sees it and changes nothing) or %q (also what adopting "+
				"and changing it need); a person decides, and the bootstrap script grants it", where, n.Access, AccessObserve, AccessChange)
		}
		if n.AllowNetwork && n.Access != AccessChange {
			return s, fmt.Errorf("%s: allow_network requires change access", where)
		}
		if n.IPv4 != "" {
			if !n.AllowNetwork {
				return s, fmt.Errorf("%s: ipv4 requires allow_network", where)
			}
			if _, _, err := ipv4Profile(n.IPv4); err != nil {
				return s, fmt.Errorf("%s: %w", where, err)
			}
		}
		seen[n.VMID] = true
	}
	mappings := map[string]bool{}
	for _, mp := range s.Mappings {
		where := fmt.Sprintf("[[provider.proxmox.guard.mappings]] id %q", mp.ID)
		switch {
		case !mappingIDRe.MatchString(mp.ID):
			return s, fmt.Errorf("%s: not the id of a resource mapping (a letter, then letters, digits, _ and -)", where)
		case mappings[mp.ID]:
			return s, fmt.Errorf("%s: named twice; name each mapping once", where)
		}
		mappings[mp.ID] = true
	}
	return s, nil
}

// mapping says whether the settings name a PCI resource mapping.
func (s GuardSettings) mapping(id string) bool {
	return slices.ContainsFunc(s.Mappings, func(m NamedMapping) bool { return m.ID == id })
}

// mappingPaths are the ACL paths of the named mappings (/mapping/pci/<id>).
func (s GuardSettings) mappingPaths() []string {
	var out []string
	for _, m := range s.Mappings {
		out = append(out, strings.Replace(AtMapping, "{mapping}", m.ID, 1))
	}
	return out
}

func (s GuardSettings) inRange(vmid int64) bool { return vmid >= s.VMIDMin && vmid <= s.VMIDMax }

// named is the guest named with a VMID, if any.
func (s GuardSettings) named(vmid int64) (NamedGuest, bool) {
	i := slices.IndexFunc(s.Named, func(n NamedGuest) bool { return n.VMID == vmid })
	if i < 0 {
		return NamedGuest{}, false
	}
	return s.Named[i], true
}

// isNamed says whether a guest is a named one where it is named: its VMID, node and type, and out of
// the pool (a pool's grants would reach it: PVE-0302).
func (s GuardSettings) isNamed(g Guest) bool {
	n, ok := s.named(g.VMID)
	return ok && g.Node == n.Node && g.Type == n.Type && g.Pool != s.Pool
}

// IsLab reports whether a guest is inside the boundary: in the pool and in the VMID range, or a
// named guest where it is named. The tag is not required: a VM is tagged at the end of its create,
// and a half-made one is still inside; a named guest is tagged when it is adopted.
func (s GuardSettings) IsLab(g Guest) bool {
	return g.Pool == s.Pool && s.inRange(g.VMID) || s.isNamed(g)
}

// namedNodes are the nodes, other than the settings' node, that named guests are on (sorted).
func (s GuardSettings) namedNodes() []string {
	var out []string
	for _, n := range s.Named {
		if n.Node != s.Node && !slices.Contains(out, n.Node) {
			out = append(out, n.Node)
		}
	}
	slices.Sort(out)
	return out
}

// Guest is a VM or container as the audit token sees it.
type Guest struct {
	Net0, IPConfig0 string `json:"-"`
	VMID            int64  `json:"vmid"`
	Type            string `json:"type"` // qemu or lxc
	Node            string `json:"node"`
	Name            string `json:"name"`
	Status          string `json:"status"`
	Pool            string `json:"pool,omitempty"`
	Uptime          int64  `json:"uptime,omitempty"`
	ConfigDigest    string `json:"configDigest,omitempty"` // empty when its node is offline
	// What a guest's configuration gives it, to count what a start or a resize adds (0 when
	// unknown): a VM's memory and disk (scsi0), a container's memory and root filesystem.
	MemoryMiB int64  `json:"memoryMiB,omitempty"`
	DiskGiB   int64  `json:"diskGiB,omitempty"`
	Network   string `json:"network,omitempty"` // network recorded in the provider ownership marker
	// DiskStorage is the storage of a container's root filesystem, or of a VM's disk scsi0.
	DiskStorage string `json:"diskStorage,omitempty"`
	// A VM's machine type and PCI devices passed through (hostpciN, by their number), as its
	// configuration has them, and the memory it uses now (MiB, while it runs): what the checks of
	// passthrough read (PVE-05xx, NeedOf). Not part of the baseline.
	Machine    string         `json:"-"`
	HostPCI    map[int]string `json:"-"`
	MemUsedMiB int64          `json:"-"`
	// A running VM may still hold devices removed or replaced for its next boot.
	ReleasingPCI map[int]string `json:"-"`
}

// Facts are what the guard decides from. Gathering is apart from checking, so that the checks are
// pure.
type Facts struct {
	Quorate                 bool
	NodesTotal, NodesOnline int
	NodeOnline              bool // the settings' node
	Guests                  []Guest
	MemAvailable            int64 // bytes, on the node
	DiskTotal, DiskUsed     int64 // bytes, of the disk storage
	ImportStorages          []string
	// Permissions are the operating token's: path -> privilege -> 1 when held.
	Permissions map[string]map[string]int
	// NamedNodes are the room on each other node a named guest is on (GuardSettings.namedNodes):
	// a change of a named guest there needs its room there.
	NamedNodes map[string]Room
	// Mappings are the cluster's PCI resource mappings the audit token sees (id -> node -> entry),
	// and PCI the PCI devices of each node inside the boundary that a named mapping has an entry
	// on: read only when the settings name mappings.
	Mappings map[string]map[string]MappingEntry
	PCI      map[string][]PCIDevice
}

// MappingEntry is a PCI resource mapping's entry for one node: the device's addresses (one, or
// several Proxmox may choose from), the vendor and device IDs it expects ("10de:1c03"), and the
// IOMMU group it expects (-1 when it says none).
type MappingEntry struct {
	Ambiguous  bool // multiple entries on one node, no unique assignment
	Paths      []string
	ID         string
	IOMMUGroup int
}

// parseMappingEntry reads one entry of a mapping's map ("node=pve,path=0000:01:00.0,id=10de:1c03,iommugroup=14").
func parseMappingEntry(v string) (node string, e MappingEntry) {
	e.IOMMUGroup = -1
	for part := range strings.SplitSeq(v, ",") {
		k, x, _ := strings.Cut(part, "=")
		switch k {
		case "node":
			node = x
		case "path":
			e.Paths = strings.Split(x, ";")
		case "id":
			e.ID = x
		case "iommugroup":
			if n, err := strconv.Atoi(x); err == nil {
				e.IOMMUGroup = n
			}
		}
	}
	return node, e
}

// PCIDevice is a PCI device of a node (GET /nodes/{node}/hardware/pci; bridges, memory
// controllers and processors are left out, as Proxmox lists them): its address
// ("0000:01:00.0"), class, vendor and device IDs ("0x10de", "0x1c03"), and its IOMMU group (-1 when
// the node's IOMMU is off).
type PCIDevice struct {
	ID         string `json:"id"`
	Class      string `json:"class"`
	Vendor     string `json:"vendor"`
	Device     string `json:"device"`
	IOMMUGroup int    `json:"iommugroup"`
}

// pciMatches says whether a device of a node (its address, "0000:01:00.1") is one a mapping's path
// names: that function ("0000:01:00.1"), or every function of a device ("0000:01:00").
func pciMatches(path, id string) bool {
	if strings.Count(path, ":") == 1 {
		path = "0000:" + path
	}
	if strings.Contains(path[strings.LastIndexByte(path, ':')+1:], ".") {
		return strings.EqualFold(path, id)
	}
	return pciSlot(id) == strings.ToLower(path)
}

// pciSlot is a PCI address without its function ("0000:01:00.1" -> "0000:01:00"): the device, whose
// functions (a GPU's display and audio) go to a guest together. A short address ("01:00.0") gets
// the domain 0000.
func pciSlot(addr string) string {
	if strings.Count(addr, ":") == 1 {
		addr = "0000:" + addr
	}
	if i := strings.LastIndexByte(addr, '.'); i > strings.LastIndexByte(addr, ':') {
		addr = addr[:i]
	}
	return strings.ToLower(addr)
}

// Room is what a node has left: whether it is online, its memory available and its disk storage's
// size and use (bytes; DiskTotal is 0 when the storage is unknown on it).
type Room struct {
	Online                            bool
	MemAvailable, DiskTotal, DiskUsed int64
}

// Guard calls.
var (
	clusterStatus = protocol.Call{Method: "GET", Path: "/cluster/status"}
	nodeStatus    = protocol.Call{Method: "GET", Path: "/nodes/{node}/status"}
	storageStatus = protocol.Call{Method: "GET", Path: "/nodes/{node}/storage/{storage}/status"}
	storages      = protocol.Call{Method: "GET", Path: "/nodes/{node}/storage", Query: []string{"content"}}
	permissions   = protocol.Call{Method: "GET", Path: "/access/permissions", Query: []string{"userid", "path"}}
	// The cluster's PCI resource mappings (listed for whoever may audit, use or change each) and a
	// node's PCI devices (Sys.Audit): read only when the settings name mappings.
	pciMappings = protocol.Call{Method: "GET", Path: "/cluster/mapping/pci"}
	nodePCI     = protocol.Call{Method: "GET", Path: "/nodes/{node}/hardware/pci"}
)

// GuardCalls are the reads the guard makes.
var GuardCalls = []protocol.Call{clusterStatus, listVMs, getConfig, getLXCConfig, nodeStatus, storageStatus, storages, permissions,
	pciMappings, nodePCI, getPending}

// Gather reads the facts through the host (the audit token).
func Gather(c *kit.Client, s GuardSettings) (*Facts, error) {
	f := &Facts{}
	var status []struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Quorate int    `json:"quorate"`
		Nodes   int    `json:"nodes"`
		Online  int    `json:"online"`
	}
	if err := get(c, clusterStatus, nil, nil, &status); err != nil {
		return nil, err
	}
	online := map[string]bool{}
	for _, e := range status {
		switch e.Type {
		case "cluster":
			f.Quorate, f.NodesTotal = e.Quorate == 1, e.Nodes
		case "node":
			if e.Online == 1 {
				f.NodesOnline++
				online[e.Name] = true
			}
		}
	}
	if f.NodesTotal == 0 { // one node, no cluster
		f.NodesTotal, f.Quorate = f.NodesOnline, true
	}
	f.NodeOnline = online[s.Node]

	var rs []struct {
		VMID     int64  `json:"vmid"`
		Type     string `json:"type"`
		Node     string `json:"node"`
		Name     string `json:"name"`
		Status   string `json:"status"`
		Pool     string `json:"pool"`
		Uptime   int64  `json:"uptime"`
		Template int    `json:"template"`
		Mem      int64  `json:"mem"`
	}
	if err := get(c, listVMs, nil, map[string][]string{"type": {"vm"}}, &rs); err != nil {
		return nil, err
	}
	for _, r := range rs {
		if r.Type != "qemu" && r.Type != "lxc" {
			continue
		}
		g := Guest{VMID: r.VMID, Type: r.Type, Node: r.Node, Name: r.Name, Status: r.Status, Pool: r.Pool, Uptime: r.Uptime}
		if r.Status == "running" {
			g.MemUsedMiB = r.Mem >> 20
		}
		switch {
		case !online[g.Node]:
		case g.Type == "lxc":
			var cfg ctConfig
			if err := get(c, getLXCConfig, ids(g.Node, g.VMID), nil, &cfg); err != nil {
				return nil, err
			}
			g.Net0 = cfg.Net0
			g.ConfigDigest, g.MemoryMiB, g.DiskGiB, g.DiskStorage = cfg.Digest, cfg.MemoryMiB, cfg.RootfsGiB, diskStorage(cfg.Rootfs)
		default:
			var cfg vmConfig
			if err := get(c, getConfig, ids(g.Node, g.VMID), nil, &cfg); err != nil {
				return nil, err
			}
			g.ConfigDigest, g.MemoryMiB, g.DiskGiB, g.DiskStorage = cfg.Digest, cfg.Memory, cfg.DiskGiB, diskStorage(cfg.SCSI0)
			g.Net0, g.IPConfig0 = cfg.Net0, cfg.IPConfig0
			g.Machine, g.HostPCI = cfg.Machine, cfg.HostPCI
			if m, ok := markerOf(Kind, cfg.Description); ok {
				g.Network = m.Network
			} else if m, ok := parseOldMarker(cfg.Description); ok {
				g.Network = m.Network
			}
		}
		f.Guests = append(f.Guests, g)
	}
	slices.SortFunc(f.Guests, func(a, b Guest) int { return int(a.VMID - b.VMID) })

	var err error
	if f.NodeOnline {
		if f.MemAvailable, err = memAvailable(c, s.Node); err != nil {
			return nil, err
		}
		if f.DiskTotal, f.DiskUsed, err = storageUse(c, s.Node, s.DiskStorage); err != nil {
			return nil, err
		}
		var st []struct {
			Storage string `json:"storage"`
		}
		if err := get(c, storages, map[string]string{"node": s.Node}, map[string][]string{"content": {"import"}}, &st); err != nil {
			return nil, err
		}
		for _, x := range st {
			f.ImportStorages = append(f.ImportStorages, x.Storage)
		}
	}
	for _, node := range s.namedNodes() {
		r := Room{Online: online[node]}
		if r.Online {
			if r.MemAvailable, err = memAvailable(c, node); err != nil {
				return nil, err
			}
			// The disk storage may not be on that node: then its size is unknown, and only a change
			// that grows a disk there is blocked (PVE-0202).
			r.DiskTotal, r.DiskUsed, _ = storageUse(c, node, s.DiskStorage)
		}
		if f.NamedNodes == nil {
			f.NamedNodes = map[string]Room{}
		}
		f.NamedNodes[node] = r
	}
	if err := get(c, permissions, nil, map[string][]string{"userid": {s.OperatingToken}}, &f.Permissions); err != nil {
		return nil, fmt.Errorf("the operating token's permissions: %w", err)
	}
	if len(s.Mappings) > 0 {
		if err := gatherPCI(c, s, f, online); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// gatherPCI reads the cluster's PCI resource mappings, and the PCI devices of each online node of
// the boundary (the settings' node, those of named guests) that a named mapping has an entry on.
func gatherPCI(c *kit.Client, s GuardSettings, f *Facts, online map[string]bool) error {
	var ms []struct {
		ID  string   `json:"id"`
		Map []string `json:"map"`
	}
	if err := get(c, pciMappings, nil, nil, &ms); err != nil {
		return fmt.Errorf("the cluster's PCI resource mappings: %w", err)
	}
	f.Mappings = map[string]map[string]MappingEntry{}
	for _, m := range ms {
		f.Mappings[m.ID] = map[string]MappingEntry{}
		for _, v := range m.Map {
			if node, e := parseMappingEntry(v); node != "" {
				// Proxmox can select any candidate for a node. Never
				// authorize one based on checks of a different candidate.
				if _, multiple := f.Mappings[m.ID][node]; multiple {
					e = MappingEntry{Ambiguous: true}
				}
				f.Mappings[m.ID][node] = e
			}
		}
	}
	f.PCI = map[string][]PCIDevice{}
	for _, node := range append([]string{s.Node}, s.namedNodes()...) {
		used := slices.ContainsFunc(s.Mappings, func(m NamedMapping) bool { _, ok := f.Mappings[m.ID][node]; return ok })
		if !online[node] || !used {
			continue
		}
		var ds []PCIDevice
		if err := get(c, nodePCI, map[string]string{"node": node}, nil, &ds); err != nil {
			return fmt.Errorf("the PCI devices of node %s: %w", node, err)
		}
		f.PCI[node] = ds
	}
	// GET /config applies pending changes. /pending also gives the old
	// values still in use. Check all slots, even those we cannot configure.
	for i := range f.Guests {
		g := &f.Guests[i]
		if _, used := f.PCI[g.Node]; !used || g.Type != "qemu" || g.Status == "stopped" {
			continue
		}
		var entries []pendingEntry
		if err := get(c, getPending, ids(g.Node, g.VMID), nil, &entries); err != nil {
			return err
		}
		if len(entries) == 0 {
			return fmt.Errorf("PVE-0506: cannot check PCI use of VM %d: empty pending configuration; check audit access", g.VMID)
		}
		for _, e := range entries {
			n, ok := strings.CutPrefix(e.Key, "hostpci")
			if !ok {
				continue
			}
			slot, err := strconv.Atoi(n)
			if len(e.Value) == 0 && len(e.Pending) > 0 {
				continue
			} // newly attached at next boot
			var value string
			if err != nil || slot < 0 || json.Unmarshal(e.Value, &value) != nil || value == "" {
				return fmt.Errorf("PVE-0506: cannot check PCI use of VM %d: invalid current %s; check the VM configuration", g.VMID, e.Key)
			}
			if value != g.HostPCI[slot] {
				if g.ReleasingPCI == nil {
					g.ReleasingPCI = map[int]string{}
				}
				g.ReleasingPCI[slot] = value
			}
		}
	}
	return nil
}

// memAvailable is the memory available on a node (bytes).
func memAvailable(c *kit.Client, node string) (int64, error) {
	var ns struct {
		Memory struct {
			Free      int64 `json:"free"`
			Available int64 `json:"available"`
		} `json:"memory"`
	}
	if err := get(c, nodeStatus, map[string]string{"node": node}, nil, &ns); err != nil {
		return 0, err
	}
	if ns.Memory.Available == 0 { // older Proxmox VE reports only free memory
		return ns.Memory.Free, nil
	}
	return ns.Memory.Available, nil
}

// storageUse is a storage's size and use on a node (bytes).
func storageUse(c *kit.Client, node, storage string) (total, used int64, err error) {
	var ss struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
	}
	if err := get(c, storageStatus, map[string]string{"node": node, "storage": storage}, nil, &ss); err != nil {
		return 0, 0, err
	}
	return ss.Total, ss.Used, nil
}

// Need is what the changes of one apply need of the node and the storage, guest by guest (a VM or
// a container):
//
//   - a VM created and started: its memory and disk, once;
//   - a stopped guest started: its memory (its new memory if it is resized too);
//   - a running VM that has or is given a PCI device passed through: what of its memory it does
//     not use now (all of it is pinned when it next starts: no ballooning, no sharing);
//   - a running guest resized: what its memory grows by;
//   - a disk grown: what it grows by (a container's root filesystem only when it is on the disk
//     storage: one elsewhere is outside the boundary, PVE-0304).
//
// A guest the guard cannot read is counted at the size the change asks for (an upper bound).
type Need struct {
	Creates   int
	MemoryMiB int64
	DiskGiB   int64
}

// NeedOf sums the changes, with what the guests' configurations say now; diskStorage is the
// storage whose room PVE-0202 checks.
func NeedOf(changes []protocol.Change, guests []Guest, diskStorage string) Need {
	type vm struct {
		created, started bool
		memory, disk     int64 // asked by the changes (0: not changed)
		passthrough      bool  // the changes pass a PCI device through to it
	}
	byVMID := map[string]*vm{}
	var order []string
	for _, c := range changes {
		id := c.IDs["vmid"]
		v := byVMID[id]
		if v == nil {
			v = &vm{}
			byVMID[id] = v
			order = append(order, id)
		}
		v.created = v.created || c.Op == OpCreate || c.Op == OpCreateTemplate
		for _, r := range c.Requests {
			switch r.Path {
			case startVM.Path, startLXC.Path:
				v.started = true
			case createVM.Path, setConfig.Path, setLXCConfig.Path:
				if x := r.Params["memory"]; len(x) == 1 {
					v.memory, _ = strconv.ParseInt(x[0], 10, 64)
				}
				for k := range r.Params {
					v.passthrough = v.passthrough || strings.HasPrefix(k, "hostpci")
				}
			case resizeDisk.Path, resizeLXC.Path:
				if x := r.Params["size"]; len(x) == 1 {
					v.disk, _ = strconv.ParseInt(strings.TrimSuffix(x[0], "G"), 10, 64)
				}
			}
		}
	}
	now := map[string]Guest{}
	for _, g := range guests {
		if g.Type == "qemu" || g.Type == "lxc" {
			now[strconv.FormatInt(g.VMID, 10)] = g
		}
	}
	var n Need
	for _, id := range order {
		v := byVMID[id]
		g, known := now[id]
		switch {
		case v.created:
			n.Creates++
			n.MemoryMiB += v.memory
			n.DiskGiB += v.disk
			continue
		case !known:
			n.MemoryMiB += v.memory
			n.DiskGiB += v.disk
			continue
		}
		running := g.Status == "running"
		memory := g.MemoryMiB
		if v.memory > 0 {
			memory = v.memory
		}
		pinned := g.Type == "qemu" && (v.passthrough || len(g.HostPCI) > 0)
		switch {
		case !running && v.started:
			n.MemoryMiB += memory
		case running && pinned:
			if d := memory - g.MemUsedMiB; d > 0 {
				n.MemoryMiB += d
			}
		case running && v.memory > g.MemoryMiB:
			n.MemoryMiB += v.memory - g.MemoryMiB
		}
		if v.disk > g.DiskGiB && (g.Type != "lxc" || g.DiskStorage == diskStorage) {
			n.DiskGiB += v.disk - g.DiskGiB
		}
	}
	return n
}

func finding(code, sev, format string, args ...any) protocol.Finding {
	return protocol.Finding{Code: code, Severity: sev, Message: fmt.Sprintf(format, args...)}
}

// Check is the guard before an apply.
func Check(s GuardSettings, m protocol.Manifest, f *Facts, changes []protocol.Change) []protocol.Finding {
	var out []protocol.Finding
	add := func(code, sev, format string, args ...any) { out = append(out, finding(code, sev, format, args...)) }
	ok, warn, block := protocol.SeverityOK, protocol.SeverityWarn, protocol.SeverityBlock

	// The cluster.
	if f.Quorate {
		add("PVE-0001", ok, "the cluster is quorate")
	} else {
		add("PVE-0001", block, "the cluster is not quorate: nothing may be changed until it is")
	}
	if need := f.NodesTotal/2 + 1; f.NodesTotal > 1 && f.NodesOnline <= need {
		add("PVE-0002", warn, "%d of %d nodes are online and %d are needed for quorum: losing one more node loses quorum", f.NodesOnline, f.NodesTotal, need)
	} else {
		add("PVE-0002", ok, "%d of %d nodes online", f.NodesOnline, f.NodesTotal)
	}
	if f.NodeOnline {
		add("PVE-0003", ok, "node %s is online", s.Node)
	} else {
		add("PVE-0003", block, "node %s is not online", s.Node)
	}

	// The operating token's reach.
	grants := Grants(m, s)
	if excess := Excess(grants, s, f.Permissions); len(excess) > 0 {
		add("PVE-0101", block, "the operating token %s has permissions this provider never needs: %s; run the bootstrap script again "+
			"(mamela provider script <pome-dir> proxmox bootstrap; it removes them)", s.OperatingToken, strings.Join(excess, ", "))
	} else {
		add("PVE-0101", ok, "the operating token's permissions are within the boundary")
	}
	if missing := Missing(grants, f.Permissions); len(missing) > 0 {
		add("PVE-0102", block, "the operating token %s lacks %s; review and run the bootstrap script again (mamela provider script <pome-dir> proxmox bootstrap)",
			s.OperatingToken, strings.Join(missing, ", "))
	} else {
		add("PVE-0102", ok, "the operating token has every permission this provider needs")
	}

	// Room on the node and the storage: the changes of named guests on another node need room there
	// (byNode), every other change on the settings' node.
	byNode := s.byNode(changes)
	n := NeedOf(byNode[s.Node], f.Guests, s.DiskStorage)
	left := (f.MemAvailable >> 20) - n.MemoryMiB
	switch {
	case left < s.MinHostMemAvailableMiB && n.MemoryMiB <= 0:
		// The changes take no memory: they cannot leave less than there is. Low memory is said,
		// and does not stop a change that does not add to it (a tag, a description).
		add("PVE-0201", protocol.SeverityWarn, "only %d MiB is available on %s (minimum %d MiB); the changes take no memory, so they go ahead",
			left, s.Node, s.MinHostMemAvailableMiB)
	case left < s.MinHostMemAvailableMiB:
		add("PVE-0201", block, "only %d MiB would remain available on %s after the changes' %d MiB (minimum %d MiB): free memory or lower min_host_mem_available_mib",
			left, s.Node, n.MemoryMiB, s.MinHostMemAvailableMiB)
	default:
		add("PVE-0201", ok, "%d MiB would remain available on %s after the changes' %d MiB", left, s.Node, n.MemoryMiB)
	}
	if f.DiskTotal <= 0 {
		add("PVE-0202", block, "the size of storage %s is unknown", s.DiskStorage)
	} else {
		after := float64(f.DiskUsed+n.DiskGiB<<30) / float64(f.DiskTotal) * 100
		if after > float64(s.MaxStorageUsedPercent) {
			add("PVE-0202", block, "storage %s would be %.1f%% used after the changes' %d GiB (maximum %d%%)", s.DiskStorage, after, n.DiskGiB, s.MaxStorageUsedPercent)
		} else {
			add("PVE-0202", ok, "storage %s would be %.1f%% used after the changes' %d GiB", s.DiskStorage, after, n.DiskGiB)
		}
	}
	if slices.Contains(f.ImportStorages, s.ImageStorage) {
		add("PVE-0203", ok, "storage %s accepts cloud images to import", s.ImageStorage)
	} else {
		add("PVE-0203", block, "storage %s does not accept importable images (content type \"import\"); run the bootstrap script (it adds it)", s.ImageStorage)
	}
	for _, node := range slices.Sorted(maps.Keys(byNode)) {
		if node != s.Node {
			out = append(out, checkNamedNode(s, node, f.NamedNodes[node], NeedOf(byNode[node], f.Guests, s.DiskStorage))...)
		}
	}

	// The boundary.
	lab := 0
	for _, g := range f.Guests {
		_, named := s.named(g.VMID)
		switch {
		case s.inRange(g.VMID) && !s.IsLab(g):
			add("PVE-0301", block, "guest %d (%s) is in the VMID range %d..%d but not in pool %s (pool %q): someone else's guest, or a create still running",
				g.VMID, g.Name, s.VMIDMin, s.VMIDMax, s.Pool, g.Pool)
		case g.Pool == s.Pool && !s.IsLab(g) && named:
			add("PVE-0302", block, "guest %d (%s) is named in [provider.proxmox.guard] and is in pool %s, outside the VMID range %d..%d: the pool's grants "+
				"reach it beyond what its name gives; a named guest stays where it is, out of the pool: take it out of pool %s", g.VMID, g.Name, s.Pool,
				s.VMIDMin, s.VMIDMax, s.Pool)
		case g.Pool == s.Pool && !s.IsLab(g):
			add("PVE-0302", block, "guest %d (%s) is in pool %s but outside the VMID range %d..%d", g.VMID, g.Name, s.Pool, s.VMIDMin, s.VMIDMax)
		case s.IsLab(g):
			lab++
		}
	}
	creates := NeedOf(changes, f.Guests, s.DiskStorage).Creates
	if int64(lab+creates) > s.MaxVMs {
		add("PVE-0303", block, "the boundary has %d VM(s); %d more would exceed max_vms %d", lab, creates, s.MaxVMs)
	} else {
		add("PVE-0303", ok, "the boundary has %d VM(s) and the changes create %d; max_vms is %d", lab, creates, s.MaxVMs)
	}
	outside := 0
	for _, c := range changes {
		for _, why := range Outside(s, c, f.Guests) {
			add("PVE-0304", block, "%s %s: %s; the declaration (Proxmox.Site) and [provider.proxmox.guard] must agree", c.Op, c.Resource, why)
			outside++
		}
	}
	if outside == 0 {
		named := ""
		if len(s.Named) > 0 {
			named = fmt.Sprintf(", or on the %d named guest(s) where they are named", len(s.Named))
		}
		add("PVE-0304", ok, "every change stays on node %s, in pool %s and VMIDs %d..%d%s", s.Node, s.Pool, s.VMIDMin, s.VMIDMax, named)
	}
	out = append(out, checkNamed(s, f.Guests)...)
	out = append(out, checkGuestNetworks(s, f.Guests, changes)...)
	out = append(out, checkStaticAddresses(s, f.Guests, changes)...)
	out = append(out, checkPassthrough(s, f, changes)...)
	return out
}

// byNode groups changes by the node whose room they need: a change of a named guest on another
// node needs that node's; every other change is counted on the settings' node (one on another node
// is outside the boundary anyway: PVE-0304).
func (s GuardSettings) byNode(changes []protocol.Change) map[string][]protocol.Change {
	out := map[string][]protocol.Change{s.Node: nil}
	for _, c := range changes {
		node := s.Node
		if vmid, err := strconv.ParseInt(c.IDs["vmid"], 10, 64); err == nil {
			if n, ok := s.named(vmid); ok && n.Node == c.IDs["node"] {
				node = n.Node
			}
		}
		out[node] = append(out[node], c)
	}
	return out
}

// checkNamedNode checks the room the changes of named guests on another node need there: that node
// online, its memory and its disk storage (when a disk grows there), with the same thresholds.
func checkNamedNode(s GuardSettings, node string, r Room, n Need) []protocol.Finding {
	block := protocol.SeverityBlock
	if !r.Online {
		return []protocol.Finding{finding("PVE-0003", block, "node %s (of named guests) is not online: their changes cannot be made", node)}
	}
	var out []protocol.Finding
	if left := (r.MemAvailable >> 20) - n.MemoryMiB; left < s.MinHostMemAvailableMiB && n.MemoryMiB <= 0 {
		out = append(out, finding("PVE-0201", protocol.SeverityWarn, "only %d MiB is available on %s (minimum %d MiB); the named guests' changes take no memory, so they go ahead",
			left, node, s.MinHostMemAvailableMiB))
	} else if left < s.MinHostMemAvailableMiB {
		out = append(out, finding("PVE-0201", block, "only %d MiB would remain available on %s after the named guests' changes' %d MiB (minimum %d MiB): "+
			"free memory or lower min_host_mem_available_mib", left, node, n.MemoryMiB, s.MinHostMemAvailableMiB))
	} else {
		out = append(out, finding("PVE-0201", protocol.SeverityOK, "%d MiB would remain available on %s after the named guests' changes' %d MiB",
			left, node, n.MemoryMiB))
	}
	switch {
	case n.DiskGiB == 0:
	case r.DiskTotal <= 0:
		out = append(out, finding("PVE-0202", block, "the size of storage %s on %s is unknown (is it on that node?): a disk cannot grow there", s.DiskStorage, node))
	default:
		after := float64(r.DiskUsed+n.DiskGiB<<30) / float64(r.DiskTotal) * 100
		if after > float64(s.MaxStorageUsedPercent) {
			out = append(out, finding("PVE-0202", block, "storage %s on %s would be %.1f%% used after the named guests' changes' %d GiB (maximum %d%%)",
				s.DiskStorage, node, after, n.DiskGiB, s.MaxStorageUsedPercent))
		} else {
			out = append(out, finding("PVE-0202", protocol.SeverityOK, "storage %s on %s would be %.1f%% used after the named guests' changes' %d GiB",
				s.DiskStorage, node, after, n.DiskGiB))
		}
	}
	return out
}

// checkNamed checks that each named guest is where it is named: a guest with its VMID, of its type,
// on its node. One that is not (gone, migrated, another guest at its VMID) is outside the boundary
// (read-only, Foreign), and the operating token still holds what its name gives on its VMID: with
// access "change", that blocks every apply until a person fixes the settings and the grants.
func checkNamed(s GuardSettings, guests []Guest) []protocol.Finding {
	if len(s.Named) == 0 {
		return nil
	}
	var out []protocol.Finding
	for _, n := range s.Named {
		var why string
		switch i := slices.IndexFunc(guests, func(g Guest) bool { return g.VMID == n.VMID }); {
		case i < 0:
			why = "no guest has that VMID now"
		case guests[i].Type != n.Type:
			why = fmt.Sprintf("guest %d (%s) is a %s, not a %s: another guest has its VMID now", n.VMID, guests[i].Name, typeName(guests[i].Type), typeName(n.Type))
		case guests[i].Node != n.Node:
			why = fmt.Sprintf("guest %d (%s) is on node %s, not %s: it was migrated", n.VMID, guests[i].Name, guests[i].Node, n.Node)
		default:
			continue // where it is named (in Mamela's pool: PVE-0302)
		}
		sev, reach := protocol.SeverityWarn, "read"
		if n.Access == AccessChange {
			sev, reach = protocol.SeverityBlock, "change"
		}
		out = append(out, finding("PVE-0305", sev, "guest %d is named in [provider.proxmox.guard] as a %s on %s, but %s. It is outside the boundary: "+
			"nothing of it is changed (read-only), yet the operating token may %s whatever has VMID %d (access %s). Name it where it is (node, type), "+
			"or remove its entry and run the bootstrap script again (it takes the grant on /vms/%d away)",
			n.VMID, typeName(n.Type), n.Node, why, reach, n.VMID, n.Access, n.VMID))
	}
	if len(out) == 0 {
		out = append(out, finding("PVE-0305", protocol.SeverityOK, "the %d named guest(s) are where they are named", len(s.Named)))
	}
	return out
}

func typeName(t string) string {
	switch t {
	case "lxc":
		return "container (lxc)"
	case "qemu":
		return "VM (qemu)"
	}
	return t
}

// Outside lists how a change leaves the boundary the operator set: another node, a VMID out of the
// range (and not a named guest's), another pool, storage, bridge or tag. A container's change is
// checked against the guest it names (guests, as the audit token sees them): a container in the
// pool, or the named container where it is named, whose root filesystem is on the disk storage,
// keeping the tag. A named guest's change must be a container's, on its node, and its access
// "change".
func Outside(s GuardSettings, c protocol.Change, guests []Guest) []string {
	var out []string
	vmid, err := strconv.ParseInt(c.IDs["vmid"], 10, 64)
	if n, named := s.named(vmid); err == nil && named {
		out = append(out, outsideNamed(n, c)...)
	} else {
		if c.IDs["node"] != s.Node {
			out = append(out, fmt.Sprintf("node %q is not %s", c.IDs["node"], s.Node))
		}
		if err != nil || !s.inRange(vmid) {
			out = append(out, fmt.Sprintf("VMID %q is not in %d..%d, and no guest is named with it in [provider.proxmox.guard]", c.IDs["vmid"], s.VMIDMin, s.VMIDMax))
		}
	}
	if st, ok := c.IDs["storage"]; ok && st != s.ImageStorage {
		out = append(out, fmt.Sprintf("storage %q is not %s", st, s.ImageStorage))
	}
	param := func(r protocol.Approved, k string) (string, bool) {
		v := r.Params[k]
		if len(v) != 1 {
			return "", false
		}
		return v[0], true
	}
	for _, r := range c.Requests {
		switch r.Path {
		case createVM.Path:
			if v, _ := param(r, "pool"); v != s.Pool {
				out = append(out, fmt.Sprintf("pool %q is not %s", v, s.Pool))
			}
			if v, _ := param(r, "scsi0"); !strings.HasPrefix(v, s.DiskStorage+":") {
				out = append(out, fmt.Sprintf("disk %q is not on %s", v, s.DiskStorage))
			}
			if v, _ := param(r, "net0"); !slices.Contains(strings.Split(v, ","), "bridge="+s.Bridge) {
				out = append(out, fmt.Sprintf("network %q is not on bridge %s", v, s.Bridge))
			}
			if v, ok := param(r, "ide2"); ok && !strings.HasPrefix(v, s.ImageStorage+":") {
				out = append(out, fmt.Sprintf("seed %q is not on %s", v, s.ImageStorage))
			}
		case setConfig.Path:
			switch v, ok := param(r, "tags"); {
			case !ok:
			case c.Kind == KindExistingVM && !slices.Contains(splitTags(v), s.Tag):
				out = append(out, fmt.Sprintf("tags %q do not keep %s", v, s.Tag))
			case c.Kind != KindExistingVM && v != s.Tag:
				out = append(out, fmt.Sprintf("tag %q is not %s", v, s.Tag))
			}
			if v, ok := param(r, "ide2"); ok && !strings.HasPrefix(v, s.ImageStorage+":") {
				out = append(out, fmt.Sprintf("seed %q is not on %s", v, s.ImageStorage))
			}
		case cloneVM.Path:
			if v, _ := param(r, "pool"); v != s.Pool {
				out = append(out, fmt.Sprintf("pool %q is not %s", v, s.Pool))
			}
			if v, _ := param(r, "newid"); v != c.IDs["vmid"] {
				out = append(out, fmt.Sprintf("the clone's VMID %q is not the change's %s", v, c.IDs["vmid"]))
			}
			if v, _ := param(r, "full"); v != "0" {
				out = append(out, "a clone is linked (full=0)")
			}
			if t, err := strconv.ParseInt(c.IDs["template"], 10, 64); err != nil || !s.inRange(t) {
				out = append(out, fmt.Sprintf("template %q is not in %d..%d", c.IDs["template"], s.VMIDMin, s.VMIDMax))
			}
		}
	}
	switch c.Kind {
	case KindLXC:
		out = append(out, outsideContainer(s, c, guests)...)
	case KindExistingVM:
		out = append(out, outsideExistingVM(s, c, guests)...)
	}
	return out
}

// outsideNamed lists how a change of a named guest leaves the boundary: it is not a change of the
// kind of the guest's type (a container's: ProxmoxLXC; a VM's: ProxmoxExistingVM), it is one that
// never reaches a named guest (deleting it), it is on another node than the guest is named on, or
// the guest's access is only "observe".
func outsideNamed(n NamedGuest, c protocol.Change) []string {
	var out []string
	if slices.Contains(neverNamed, c.Op) {
		out = append(out, fmt.Sprintf("guest %d is a named guest (%s on %s): Mamela never deletes a named guest (a production guest the operator "+
			"named into the boundary); a person deletes it by hand (%s destroy %d on %s), after removing its declaration and its "+
			"[[provider.proxmox.guard.named]] entry", n.VMID, n.Type, n.Node, guestCommand(n.Type),
			n.VMID, n.Node))
	}
	if want := namedKind(n.Type); c.Kind != want {
		out = append(out, fmt.Sprintf("VMID %d is a named guest (%s on %s): only a %s's changes may reach it", n.VMID, n.Type, n.Node, want))
	}
	if c.IDs["node"] != n.Node {
		out = append(out, fmt.Sprintf("node %q is not %s, where guest %d is named", c.IDs["node"], n.Node, n.VMID))
	}
	if n.Access != AccessChange {
		out = append(out, fmt.Sprintf("guest %d is named with access %q: Mamela may only read it; when a person decides Mamela may change it, "+
			"set access = %q in its [[provider.proxmox.guard.named]] entry and run the bootstrap script again", n.VMID, n.Access, AccessChange))
	}
	return out
}

// outsideContainer lists how a container's change leaves the boundary: the guest it names is not a
// container in the pool on the node (or, named, out of the pool where it is named), its root
// filesystem is not on the disk storage, or the tags it sets lack the tag.
func outsideContainer(s GuardSettings, c protocol.Change, guests []Guest) []string {
	var out []string
	i := slices.IndexFunc(guests, func(g Guest) bool { return strconv.FormatInt(g.VMID, 10) == c.IDs["vmid"] })
	var g Guest
	switch {
	case i < 0:
		out = append(out, fmt.Sprintf("no guest has VMID %q", c.IDs["vmid"]))
	case guests[i].Type != "lxc":
		g = guests[i]
		out = append(out, fmt.Sprintf("guest %d (%s) is a VM (%s), not a container", g.VMID, g.Name, g.Type))
	default:
		g = guests[i]
		_, named := s.named(g.VMID)
		switch {
		case named && g.Pool == s.Pool:
			out = append(out, fmt.Sprintf("named container %d (%s) is in pool %s, outside the VMIDs %d..%d: a named guest stays out of the pool",
				g.VMID, g.Name, s.Pool, s.VMIDMin, s.VMIDMax))
		case !named && g.Pool != s.Pool:
			out = append(out, fmt.Sprintf("container %d (%s) is in pool %q, not %s", g.VMID, g.Name, g.Pool, s.Pool))
		}
		if g.Node != c.IDs["node"] {
			out = append(out, fmt.Sprintf("container %d (%s) is on node %s, not %s", g.VMID, g.Name, g.Node, c.IDs["node"]))
		}
	}
	for _, r := range c.Requests {
		switch r.Path {
		case resizeLXC.Path:
			if g.Type == "lxc" && g.DiskStorage != s.DiskStorage {
				out = append(out, fmt.Sprintf("the root filesystem of container %d is on storage %q, not %s", g.VMID, g.DiskStorage, s.DiskStorage))
			}
		case setLXCConfig.Path:
			if v, ok := r.Params["tags"]; ok && (len(v) != 1 || !slices.Contains(splitTags(v[0]), s.Tag)) {
				out = append(out, fmt.Sprintf("tags %q do not keep %s", strings.Join(v, ","), s.Tag))
			}
		}
	}
	return out
}

// existingVMParams are the only parameters an existing VM's configuration changes may send: the
// keys of the table (vmconfig.go), the tag and the marker, "delete" of a removable key of the table
// only, and the digest. Never a drive (scsiN, ideN, virtioN, sataN, efidisk0, tpmstate0).
var existingVMParams = append(vmKeyNames(), "tags", "description", "delete", "digest")

// existingVMKeysText says which keys of an existing VM Mamela changes ("cores, memory, ...,
// hostpci0..hostpci3").
func existingVMKeysText() string {
	var out []string
	for _, k := range vmKeys {
		if n := k.names(); len(n) > 1 {
			out = append(out, n[0]+".."+n[len(n)-1])
		} else {
			out = append(out, n[0])
		}
	}
	return strings.Join(append(out, "tags"), ", ")
}

// outsideExistingVM lists how an existing VM's change leaves the boundary: the guest it names is
// not a VM in the pool on the node (or, named, out of the pool where it is named), it sends a
// request other than its operations' (its configuration's few values, the growth of scsi0, its
// power), it names a drive, it grows a disk that is not scsi0 or a scsi0 that is not on the disk
// storage, or its description loses the change's marker line.
func outsideExistingVM(s GuardSettings, c protocol.Change, guests []Guest) []string {
	var out []string
	i := slices.IndexFunc(guests, func(g Guest) bool { return strconv.FormatInt(g.VMID, 10) == c.IDs["vmid"] })
	var g Guest
	switch {
	case i < 0:
		out = append(out, fmt.Sprintf("no guest has VMID %q", c.IDs["vmid"]))
	case guests[i].Type != "qemu":
		g = guests[i]
		out = append(out, fmt.Sprintf("guest %d (%s) is a container (%s), not a VM", g.VMID, g.Name, g.Type))
	default:
		g = guests[i]
		_, named := s.named(g.VMID)
		switch {
		case named && g.Pool == s.Pool:
			out = append(out, fmt.Sprintf("named VM %d (%s) is in pool %s, outside the VMIDs %d..%d: a named guest stays out of the pool",
				g.VMID, g.Name, s.Pool, s.VMIDMin, s.VMIDMax))
		case !named && g.Pool != s.Pool:
			out = append(out, fmt.Sprintf("VM %d (%s) is in pool %q, not %s", g.VMID, g.Name, g.Pool, s.Pool))
		}
		if g.Node != c.IDs["node"] {
			out = append(out, fmt.Sprintf("VM %d (%s) is on node %s, not %s", g.VMID, g.Name, g.Node, c.IDs["node"]))
		}
	}
	for _, r := range c.Requests {
		switch r.Path {
		case setConfig.Path:
			for _, k := range slices.Sorted(maps.Keys(r.Params)) {
				if !slices.Contains(existingVMParams, k) {
					out = append(out, fmt.Sprintf("it sets %s of VM %s: Mamela changes only %s of an existing VM (never a disk)",
						k, c.IDs["vmid"], existingVMKeysText()))
				}
			}
			if d, ok := r.Params["delete"]; ok {
				removable := removableNames()
				for _, key := range strings.Split(strings.Join(d, ","), ",") {
					if !slices.Contains(removable, key) {
						out = append(out, fmt.Sprintf("it deletes %q of VM %s: Mamela removes only %s of an existing VM (never a disk)",
							key, c.IDs["vmid"], strings.Join(removable, ", ")))
					}
				}
			}
			if d, ok := r.Params["description"]; ok {
				if name, marked := parseExistingVMMarker(strings.Join(d, "\n")); len(d) != 1 || !marked || name != nameOf(c.Resource) {
					out = append(out, fmt.Sprintf("the description it writes does not carry the marker line of %s", c.Resource))
				}
			}
		case resizeDisk.Path:
			if d := r.Params["disk"]; len(d) != 1 || d[0] != "scsi0" {
				out = append(out, fmt.Sprintf("it grows disk %q of VM %s: Mamela grows only scsi0 of an existing VM", strings.Join(d, ","), c.IDs["vmid"]))
			}
			if g.Type == "qemu" && g.DiskStorage != s.DiskStorage {
				out = append(out, fmt.Sprintf("the disk scsi0 of VM %d is on storage %q, not %s", g.VMID, g.DiskStorage, s.DiskStorage))
			}
		case startVM.Path, shutdownVM.Path, rebootVM.Path, stopVM.Path:
		default:
			out = append(out, fmt.Sprintf("%s %s is not a request of an existing VM's operations", r.Method, r.Path))
		}
	}
	return out
}

// Baseline is every guest outside the boundary, as it was before an apply, and every named guest
// where it is named, wherever its node (production guests inside the boundary one by one).
type Baseline struct {
	Schema string  `json:"schema"`
	Guests []Guest `json:"guests"`
	Named  []Named `json:"named,omitempty"`
}

// Named is a named guest as it was before an apply, and whether a change of the apply powers it
// (starts, shuts down, restarts or stops it): only such a change may change its status or restart
// it.
type Named struct {
	Guest   Guest `json:"guest"`
	Powered bool  `json:"powered,omitzero"`
}

// powerPaths are the requests that start, shut down, restart or stop a guest.
var powerPaths = []string{startVM.Path, shutdownVM.Path, rebootVM.Path, resetVM.Path, stopVM.Path,
	startLXC.Path, shutdownLXC.Path, rebootLXC.Path, stopLXC.Path}

// BaselineSchema names the baseline's format.
const BaselineSchema = "mamela-proxmox-baseline/v1"

// NewBaseline records the guests outside the boundary, and the named guests where they are named
// with whether the changes power them.
func NewBaseline(s GuardSettings, f *Facts, changes []protocol.Change) Baseline {
	b := Baseline{Schema: BaselineSchema, Guests: []Guest{}}
	for _, g := range f.Guests {
		switch {
		case !s.IsLab(g):
			b.Guests = append(b.Guests, g)
		case s.isNamed(g):
			id := strconv.FormatInt(g.VMID, 10)
			powered := slices.ContainsFunc(changes, func(c protocol.Change) bool {
				return c.IDs["vmid"] == id && slices.ContainsFunc(c.Requests, func(r protocol.Approved) bool { return slices.Contains(powerPaths, r.Path) })
			})
			b.Named = append(b.Named, Named{Guest: g, Powered: powered})
		}
	}
	return b
}

// Compare is the guard after an apply: every guest outside the boundary is as it was.
func Compare(s GuardSettings, before Baseline, f *Facts) []protocol.Finding {
	var out []protocol.Finding
	add := func(code, sev, format string, args ...any) { out = append(out, finding(code, sev, format, args...)) }
	now := map[int64]Guest{}
	for _, g := range f.Guests {
		now[g.VMID] = g
	}
	changed := 0
	for _, b := range before.Guests {
		a, ok := now[b.VMID]
		switch {
		case !ok:
			add("PVE-0401", protocol.SeverityBlock, "guest %d (%s) outside the boundary has disappeared", b.VMID, b.Name)
		case a.Status != b.Status:
			add("PVE-0402", protocol.SeverityBlock, "guest %d (%s) outside the boundary changed status: %s -> %s", b.VMID, b.Name, b.Status, a.Status)
		case b.ConfigDigest != "" && a.ConfigDigest != "" && a.ConfigDigest != b.ConfigDigest:
			add("PVE-0403", protocol.SeverityBlock, "guest %d (%s) outside the boundary: its configuration changed", b.VMID, b.Name)
		case b.Status == "running" && a.Uptime < b.Uptime:
			add("PVE-0404", protocol.SeverityBlock, "guest %d (%s) outside the boundary restarted (uptime %ds -> %ds)", b.VMID, b.Name, b.Uptime, a.Uptime)
		default:
			continue
		}
		changed++
	}
	known := map[int64]bool{}
	for _, b := range before.Guests {
		known[b.VMID] = true
	}
	for _, g := range f.Guests {
		switch {
		case known[g.VMID] || s.IsLab(g):
		case s.inRange(g.VMID):
			add("PVE-0405", protocol.SeverityWarn, "guest %d (%s) is in the VMID range but not in pool %s: a create that has not finished, or someone else's guest", g.VMID, g.Name, s.Pool)
		default:
			add("PVE-0405", protocol.SeverityWarn, "a new guest %d (%s) appeared outside the boundary (not made by Mamela)", g.VMID, g.Name)
		}
	}
	if changed == 0 {
		add("PVE-0400", protocol.SeverityOK, "all %d guests outside the boundary are unchanged", len(before.Guests))
	}
	return append(out, compareNamed(before.Named, now)...)
}

// compareNamed is the guard after an apply for the named guests, on whatever node they are: each is
// still where it is named (Mamela never deletes, moves or replaces one), and none changed status or
// restarted unless a change of the apply powered it (Mamela restarts one only when a person asks for
// it by name). Their configurations may change: Mamela changed them, or proxmox-csi attached or
// detached a volume of a VM.
func compareNamed(before []Named, now map[int64]Guest) []protocol.Finding {
	if len(before) == 0 {
		return nil
	}
	var out []protocol.Finding
	add := func(format string, args ...any) {
		out = append(out, finding("PVE-0406", protocol.SeverityBlock, format, args...))
	}
	for _, n := range before {
		b := n.Guest
		a, ok := now[b.VMID]
		switch {
		case !ok:
			add("named guest %d (%s, a %s on %s) has disappeared", b.VMID, b.Name, typeName(b.Type), b.Node)
		case a.Type != b.Type || a.Node != b.Node:
			add("named guest %d (%s) is not where it is named any more: a %s on %s, before a %s on %s", b.VMID, b.Name, typeName(a.Type), a.Node,
				typeName(b.Type), b.Node)
		case n.Powered:
		case a.Status != b.Status:
			add("named guest %d (%s) on %s changed status (%s -> %s), and no change of this apply starts or stops it: find out who did",
				b.VMID, b.Name, b.Node, b.Status, a.Status)
		case b.Status == "running" && a.Uptime < b.Uptime:
			add("named guest %d (%s) on %s restarted (uptime %ds -> %ds), and no change of this apply restarts it: find out who did",
				b.VMID, b.Name, b.Node, b.Uptime, a.Uptime)
		}
	}
	if len(out) == 0 {
		out = append(out, finding("PVE-0406", protocol.SeverityOK, "the %d named guest(s) are where they are named, and none was stopped or "+
			"restarted but by a change of the apply", len(before)))
	}
	return out
}

// guard is the provider's guard (kit.Provider.GuardFunc), with the provider's manifest.
func guard(c *kit.Client, m protocol.Manifest, in protocol.GuardParams) (protocol.GuardResult, error) {
	s, err := ParseGuardSettings(in.Settings)
	if err != nil {
		return protocol.GuardResult{}, err
	}
	f, err := Gather(c, s)
	if err != nil {
		return protocol.GuardResult{}, err
	}
	switch in.Stage {
	case protocol.GuardBefore:
		b, _ := json.Marshal(NewBaseline(s, f, in.Changes), json.Deterministic(true))
		return protocol.GuardResult{Findings: Check(s, m, f, in.Changes), Baseline: b}, nil
	case protocol.GuardAfter:
		var b Baseline
		if err := json.Unmarshal(in.Baseline, &b, json.RejectUnknownMembers(true)); err != nil || b.Schema != BaselineSchema {
			return protocol.GuardResult{}, fmt.Errorf("the baseline is not a %s (%v): run the guard before the apply", BaselineSchema, err)
		}
		return protocol.GuardResult{Findings: Compare(s, b, f)}, nil
	}
	return protocol.GuardResult{}, fmt.Errorf("guard stage %q is not before or after", in.Stage)
}

// Grant is the privileges the operating token holds on one path, each with the operations that
// need it.
type Grant struct {
	Path    string
	Privs   []string
	Reasons map[string][]string // privilege -> operations
}

// Grants are every permission the operating token needs, from the manifest's needs (observing and
// every supported operation) with the settings filled in, and those of each named guest on its own
// /vms/<vmid> (NamedPrivileges). A need on a resource mapping (AtMapping) is granted on each named
// mapping's /mapping/pci/<id>, and on none when the settings name none. The pool's grant comes
// first.
func Grants(m protocol.Manifest, s GuardSettings) []Grant {
	refs := strings.NewReplacer("{pool}", s.Pool, "{diskStorage}", s.DiskStorage, "{imageStorage}", s.ImageStorage, "{bridge}", s.Bridge, "{node}", s.Node)
	by := map[string]*Grant{}
	add := func(why string, needs []protocol.Need) {
		for _, n := range needs {
			// Only a named guest may opt into cloud-init edits.
			if n.Capability == "VM.Config.Cloudinit" {
				continue
			}
			paths := []string{refs.Replace(n.Target.Ref)}
			if n.Target.Ref == AtMapping {
				paths = s.mappingPaths() // each named mapping's, none when none is named
			}
			for _, path := range paths {
				g := by[path]
				if g == nil {
					g = &Grant{Path: path, Reasons: map[string][]string{}}
					by[path] = g
				}
				if !slices.Contains(g.Privs, n.Capability) {
					g.Privs = append(g.Privs, n.Capability)
				}
				if !slices.Contains(g.Reasons[n.Capability], why) {
					g.Reasons[n.Capability] = append(g.Reasons[n.Capability], why)
				}
			}
		}
	}
	add("observe", m.Observe)
	for _, k := range m.Kinds {
		for _, o := range k.Operations {
			if o.Support == protocol.Supported {
				add(string(o.Op), o.Needs)
			}
		}
	}
	for _, n := range s.Named {
		privs, reasons := NamedPrivileges(m, n)
		by[n.path()] = &Grant{Path: n.path(), Privs: privs, Reasons: reasons}
	}
	pool := "/pool/" + s.Pool
	paths := slices.SortedFunc(maps.Keys(by), func(a, b string) int {
		switch {
		case a == pool:
			return -1
		case b == pool:
			return 1
		}
		return strings.Compare(a, b)
	})
	var out []Grant
	for _, p := range paths {
		g := *by[p]
		slices.Sort(g.Privs)
		out = append(out, g)
	}
	return out
}

// neverNamed are the operations that never reach a named guest: Mamela never deletes one (a
// production guest the operator named; a person deletes it by hand). Its grant leaves them out, so
// that Proxmox refuses them too (VM.Allocate), and the guard blocks them (PVE-0304).
var neverNamed = []protocol.Op{OpDeleteLXC, OpDelete, OpDeleteTemplate}

// guestCommand is Proxmox's command for a guest of a type: qm for a VM, pct for a container.
func guestCommand(typ string) string {
	if typ == "qemu" {
		return "qm"
	}
	return "pct"
}

// namedKind is the kind whose changes may reach a named guest of a type: a container (lxc) is a
// ProxmoxLXC, a VM (qemu) a ProxmoxExistingVM (never a ProxmoxVM, which Mamela makes and deletes).
func namedKind(typ string) protocol.ResourceKind {
	return map[string]protocol.ResourceKind{"lxc": KindLXC, "qemu": KindExistingVM}[typ]
}

// NamedPrivileges are what the operating token holds on a named guest's /vms/<vmid>, each with the
// operations that need it: what a pool's grant gives its guests (the manifest's needs on the pool),
// narrowed to the guest's kind and its access. With access "observe", observing's VM.Audit only;
// with "change", also what every operation of its kind needs there (a container's: adopt-lxc,
// configure-lxc, grow-lxc-rootfs, start-lxc, shutdown-lxc, reboot-lxc, stop-lxc; a VM's, a
// ProxmoxExistingVM's: adopt-vm, configure-vm, grow-vm-disk, start-vm, shutdown-vm, reboot-vm,
// stop-vm), but those that never reach a named guest (neverNamed: delete-lxc; a ProxmoxExistingVM
// has no delete). Nothing of the pool itself (Pool.Audit), and
// no other path: the storage and the bridge are granted already.
func NamedPrivileges(m protocol.Manifest, n NamedGuest) (privs []string, reasons map[string][]string) {
	reasons = map[string][]string{}
	add := func(why string, needs []protocol.Need) {
		for _, x := range needs {
			if (!n.AllowNetwork && x.Capability == "VM.Config.Network") || ((!n.AllowNetwork || n.IPv4 == "") && x.Capability == "VM.Config.Cloudinit") {
				continue
			}
			if x.Target.Ref != AtPool || !strings.HasPrefix(x.Capability, "VM.") {
				continue
			}
			if !slices.Contains(privs, x.Capability) {
				privs = append(privs, x.Capability)
			}
			if !slices.Contains(reasons[x.Capability], why) {
				reasons[x.Capability] = append(reasons[x.Capability], why)
			}
		}
	}
	add("observe", m.Observe)
	if n.Access == AccessChange {
		kind := namedKind(n.Type)
		for _, k := range m.Kinds {
			if k.Kind != kind {
				continue
			}
			for _, o := range k.Operations {
				if o.Support == protocol.Supported && !slices.Contains(neverNamed, o.Op) {
					add(string(o.Op), o.Needs)
				}
			}
		}
	}
	slices.Sort(privs)
	return privs, reasons
}

// allowed is what the token may hold on a path: a grant's privileges, or for a VM in the range the
// pool's (a pool's ACL reaches its guests, /vms/<vmid>).
func allowed(grants []Grant, s GuardSettings, path string) ([]string, bool) {
	for _, g := range grants {
		if g.Path == path {
			return g.Privs, true
		}
	}
	if id, ok := strings.CutPrefix(path, "/vms/"); ok {
		if vmid, err := strconv.ParseInt(id, 10, 64); err == nil && strconv.FormatInt(vmid, 10) == id && s.inRange(vmid) {
			for _, g := range grants {
				if g.Path == "/pool/"+s.Pool {
					return g.Privs, true
				}
			}
		}
	}
	return nil, false
}

// Excess lists the (path, privilege) pairs the token holds and must not.
func Excess(grants []Grant, s GuardSettings, perms map[string]map[string]int) []string {
	var out []string
	for _, path := range slices.Sorted(maps.Keys(perms)) {
		privs, found := allowed(grants, s, path)
		for _, priv := range slices.Sorted(maps.Keys(perms[path])) {
			if perms[path][priv] != 0 && (!found || !slices.Contains(privs, priv)) {
				out = append(out, path+" "+priv)
			}
		}
	}
	return out
}

// Missing lists the granted privileges the token does not hold.
func Missing(grants []Grant, perms map[string]map[string]int) []string {
	var out []string
	for _, g := range grants {
		for _, priv := range g.Privs {
			if perms[g.Path][priv] == 0 {
				out = append(out, fmt.Sprintf("%s %s (for %s)", g.Path, priv, strings.Join(g.Reasons[priv], ", ")))
			}
		}
	}
	return out
}

// checkStaticAddresses compares the static addresses recorded for managed guests and every seed
// in the proposed changes. It does not claim to discover DHCP leases or unmanaged guest addresses.
func checkStaticAddresses(s GuardSettings, guests []Guest, changes []protocol.Change) []protocol.Finding {
	assigned := map[netip.Addr]int64{}
	for _, g := range guests {
		fields := strings.Fields(g.Network)
		if !s.IsLab(g) || len(fields) < 2 || fields[0] != "static" {
			continue
		}
		if p, err := netip.ParsePrefix(fields[1]); err == nil {
			assigned[p.Addr().Unmap()] = g.VMID
		}
	}
	for _, g := range guests {
		reserveIP(assigned, g.Net0, g.VMID)
		reserveIP(assigned, g.IPConfig0, g.VMID)
	}
	var out []protocol.Finding
	for _, c := range changes {
		out = append(out, networkConflicts(assigned, guests, c)...)
		for _, a := range c.Artifacts {
			if a.Kind != protocol.ArtifactSeed || a.Network == nil || a.Network.Mode != "static" {
				continue
			}
			prefix, err := netip.ParsePrefix(a.Network.Address)
			id, idErr := strconv.ParseInt(c.IDs["vmid"], 10, 64)
			if err != nil || idErr != nil {
				out = append(out, finding("PVE-0306", protocol.SeverityBlock, "%s has an invalid static address or VMID", c.Resource))
				continue
			}
			addr := prefix.Addr().Unmap()
			if owner, used := assigned[addr]; used && owner != id {
				out = append(out, finding("PVE-0306", protocol.SeverityBlock, "%s requests static address %s already assigned to VM %d; choose another address", c.Resource, addr, owner))
			} else {
				assigned[addr] = id
			}
		}
	}
	return out
}

// checkPassthrough checks each PCI device the changes pass through to a VM (a hostpciN they set):
//
//   - PVE-0501: by a resource mapping the settings name, with only the options Mamela writes (never
//     by its address, never a ROM file);
//   - PVE-0502: the mapping exists (as the audit token sees it), with an entry for the VM's node;
//   - PVE-0503: its device is on the node, and is the one the mapping expects (vendor and device
//     IDs): the hardware has not changed under it;
//   - PVE-0504: the node's IOMMU is on (the device is in an IOMMU group);
//   - PVE-0505: no other device is in its IOMMU group but its own functions (a GPU's display and
//     audio): passing it through would take the others from the host too;
//   - PVE-0506: no other guest on the node has it, by the mapping or by the device's address,
//     running or not (two VMs sharing one start apart only);
//   - PVE-0507: a PCI Express device (pcie=1) is given to a VM whose machine is q35 (as the change
//     leaves it).
//
// A device a change replaces or removes ("delete") is checked too: Proxmox checks Mapping.Use on its
// mapping as well (check_hostpci_perm on the old value), so it must be by a named mapping
// (PVE-0501). It says nothing when no change passes or removes one.
func checkPassthrough(s GuardSettings, f *Facts, changes []protocol.Change) []protocol.Finding {
	var out []protocol.Finding
	block := func(code, format string, args ...any) {
		out = append(out, finding(code, protocol.SeverityBlock, format, args...))
	}
	guests := map[string]Guest{}
	for _, g := range f.Guests {
		guests[strconv.FormatInt(g.VMID, 10)] = g
	}
	// Observations precede every request in this plan. Reserve physical slots
	// across requests too, including different mappings for the same device.
	type slotKey struct{ node, slot string }
	reserved := map[slotKey]string{}
	for _, c := range changes {
		for _, r := range c.Requests {
			if r.Path != setConfig.Path {
				continue
			}
			vm, node := c.IDs["vmid"], c.IDs["node"]
			// What it replaces or removes: Proxmox checks the old device's mapping too.
			var touched []string
			for key := range r.Params {
				if strings.HasPrefix(key, "hostpci") {
					touched = append(touched, key)
				}
			}
			if d, ok := r.Params["delete"]; ok {
				for _, key := range strings.Split(strings.Join(d, ","), ",") {
					if strings.HasPrefix(key, "hostpci") {
						touched = append(touched, key)
					}
				}
			}
			if m, ok := r.Params["machine"]; ok && machineType(strings.Join(m, ",")) != MachineQ35 {
				// Devices omitted from this request stay attached.
				for _, i := range slices.Sorted(maps.Keys(guests[vm].HostPCI)) {
					key := "hostpci" + strconv.Itoa(i)
					if !slices.Contains(touched, key) && parsePassthrough(guests[vm].HostPCI[i]).PCIe {
						block("PVE-0507", "VM %s keeps %s (pcie=1): keep machine q35 or remove the PCI Express device in the same change", vm, key)
					}
				}
			}
			slices.Sort(touched)
			for _, key := range touched {
				i, _ := strconv.Atoi(strings.TrimPrefix(key, "hostpci"))
				old, had := guests[vm].HostPCI[i]
				if !had {
					continue
				}
				switch p := parsePassthrough(old); {
				case p.Host != "" || p.Mapping == "" || slices.ContainsFunc(p.Other, func(o string) bool { return strings.HasPrefix(o, "romfile=") }):
					block("PVE-0501", "VM %s %s %q: only root may replace or remove a device passed by its address or with a ROM file", vm, key, old)
				case !s.mapping(p.Mapping):
					block("PVE-0501", "VM %s %s: replacing or removing its device needs Mapping.Use on its mapping %s too, which is not named in "+
						"[[provider.proxmox.guard.mappings]]", vm, key, p.Mapping)
				}
			}
			for _, key := range slices.Sorted(maps.Keys(r.Params)) {
				if !strings.HasPrefix(key, "hostpci") {
					continue
				}
				before := len(out)
				where := fmt.Sprintf("VM %s %s", vm, key)
				value := strings.Join(r.Params[key], ",")
				p := parsePassthrough(value)
				switch {
				case p.Host != "" || p.Mapping == "" || len(p.Other) > 0:
					block("PVE-0501", "%s %q: Mamela passes a device only by a resource mapping (mapping=<id>, with pcie, rombar and x-vga)", where, value)
					continue
				case !s.mapping(p.Mapping):
					block("PVE-0501", "%s: mapping %s is not named in [[provider.proxmox.guard.mappings]]: a person names the mappings Mamela may "+
						"pass through, and runs the bootstrap script again (it grants Mapping.Use on each)", where, p.Mapping)
					continue
				}
				entries, known := f.Mappings[p.Mapping]
				entry, onNode := entries[node]
				switch {
				case !known:
					block("PVE-0502", "%s: the cluster has no PCI resource mapping %s (or the audit token cannot see it): make it in "+
						"Datacenter > Resource Mappings", where, p.Mapping)
					continue
				case entry.Ambiguous:
					block("PVE-0502", "%s: mapping %s has multiple entries on node %s: choose a mapping with one entry per node", where, p.Mapping, node)
					continue
				case !onNode || len(entry.Paths) == 0:
					block("PVE-0502", "%s: mapping %s has no device on node %s: add the node's device to it", where, p.Mapping, node)
					continue
				}
				devices := f.PCI[node]
				var mine []PCIDevice // the mapping's devices on the node (each function of a whole device)
				for _, path := range entry.Paths {
					found := false
					for _, d := range devices {
						if pciMatches(path, d.ID) {
							mine, found = append(mine, d), true
						}
					}
					if !found {
						block("PVE-0503", "%s: device %s of mapping %s is not on node %s (moved, removed, or a bridge)", where, path, p.Mapping, node)
					}
				}
				if len(out) > before {
					continue
				}
				slices.SortFunc(mine, func(a, b PCIDevice) int { return strings.Compare(a.ID, b.ID) })
				if entry.ID != "" {
					d := mine[0] // its first function
					if got := strings.TrimPrefix(d.Vendor, "0x") + ":" + strings.TrimPrefix(d.Device, "0x"); !strings.EqualFold(got, entry.ID) {
						block("PVE-0503", "%s: device %s on node %s is %s, and mapping %s expects %s: the hardware changed; check it and fix the mapping",
							where, d.ID, node, got, p.Mapping, entry.ID)
					}
				}
				groups := map[int]bool{}
				for _, d := range mine {
					if d.IOMMUGroup < 0 {
						block("PVE-0504", "%s: device %s has no IOMMU group: the IOMMU of node %s is off (turn on VT-d or AMD-Vi in its firmware, and "+
							"intel_iommu=on on Intel)", where, d.ID, node)
						continue
					}
					groups[d.IOMMUGroup] = true
				}
				slots := map[string]bool{}
				for _, d := range mine {
					slots[pciSlot(d.ID)] = true
				}
				for _, slot := range slices.Sorted(maps.Keys(slots)) {
					id := slotKey{node, slot}
					if owner, ok := reserved[id]; ok {
						block("PVE-0506", "%s: device %s on %s is also planned for %s: assign it only once", where, slot, node, owner)
					} else {
						reserved[id] = where
					}
				}
				for _, group := range slices.Sorted(maps.Keys(groups)) {
					var others []string
					for _, d := range devices {
						if d.IOMMUGroup == group && !slots[pciSlot(d.ID)] {
							others = append(others, fmt.Sprintf("%s (class %s)", d.ID, d.Class))
						}
					}
					if len(others) > 0 {
						block("PVE-0505", "%s: IOMMU group %d of node %s also has %s: passing mapping %s through would take them from the host too; "+
							"move the card to another slot, or pass a device whose group is its own", where, group, node, strings.Join(others, ", "), p.Mapping)
					}
				}
				for _, g := range f.Guests {
					if g.Node != node {
						continue
					}
					sameVM := strconv.FormatInt(g.VMID, 10) == vm
					// On this VM only a retained slot can collide. On neighbours
					// both the current and next configurations reserve devices.
					for _, devices := range []map[int]string{g.HostPCI, g.ReleasingPCI} {
						for _, i := range sortedKeys(devices) {
							if sameVM && slices.Contains(touched, "hostpci"+strconv.Itoa(i)) {
								continue
							}
							other := f.devicesOf(devices[i], node)
							if other.mapping == p.Mapping || overlaps(other.slots, slots) {
								block("PVE-0506", "%s: guest %d (%s, %s) has it already (hostpci%d %s): assign each device once and finish pending removals before reusing it",
									where, g.VMID, g.Name, g.Status, i, devices[i])
							} else if len(other.slots) == 0 {
								block("PVE-0506", "%s: cannot resolve guest %d hostpci%d on %s; check its mapping and audit visibility before assigning a device", where, g.VMID, i, node)
							}
						}
						if sameVM {
							break
						}
					}
				}
				if p.PCIe {
					machine := guests[vm].Machine
					if m, ok := r.Params["machine"]; ok {
						machine = strings.Join(m, ",")
					}
					if machineType(machine) != MachineQ35 {
						have := machine
						if have == "" {
							have = "none (i440fx)"
						}
						block("PVE-0507", "%s: a PCI Express device (pcie=1) needs machine q35, and VM %s's is %s: declare machine q35 with it", where, vm, have)
					}
				}
				if len(out) == before {
					out = append(out, finding("PVE-0501", protocol.SeverityOK, "%s: mapping %s, device %s on node %s, alone in its IOMMU group, no other guest has it",
						where, p.Mapping, strings.Join(entry.Paths, ";"), node))
				}
			}
		}
	}
	return out
}

// usedDevices are the devices a guest's hostpciN takes: by a mapping (its id, and its entry's
// devices on the node), or by address.
type usedDevices struct {
	mapping string
	slots   map[string]bool
}

// devicesOf reads what a hostpciN value of a guest on a node takes.
func (f *Facts) devicesOf(value, node string) usedDevices {
	p := parsePassthrough(value)
	u := usedDevices{mapping: p.Mapping, slots: map[string]bool{}}
	paths := strings.Split(p.Host, ";")
	if p.Mapping != "" {
		paths = f.Mappings[p.Mapping][node].Paths
	}
	for _, path := range paths {
		if path != "" {
			u.slots[pciSlot(path)] = true
		}
	}
	return u
}

// overlaps says whether two sets of devices share one.
func overlaps(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}
