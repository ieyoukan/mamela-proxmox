package proxmox

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ieyoukan/mamela/provider/kit"
	"github.com/ieyoukan/mamela/provider/protocol"
)

// A container (LXC) on Proxmox VE that a person made by hand, which Mamela manages once a person
// adopts it. Mamela never creates a container, and never deletes one by itself: not when its
// declaration is removed (it is not Mamela's making: ADR 0013 of Mamela), only when a person asks
// for it by name (delete-lxc).
//
//   - Declaring: the declaration names the container by its VMID, inside the site's boundary
//     (node, pool, VMID range), or, named (Proxmox.named_lxc), an existing container outside the
//     pool and the range, on its node, that the operator names in the guard's settings too
//     ([[provider.proxmox.guard.named]]): it is adopted where it is, never moved into the pool.
//     Until a person adopts it, observe reports it as one to adopt (kit.Adopter), and the plan
//     shows what would change (previews) and changes nothing.
//   - Adopting (adopt-lxc, explicit): one change of its configuration, based on the configuration
//     observed (its digest), appends this provider's marker line to its description and the site's
//     tag to its tags; what people wrote there stays. Nothing else changes, and it is not
//     restarted.
//   - Managing: only the values its declaration gives (cores, memory, swap, start at boot, the
//     size of its root filesystem, running or stopped). An omitted value is never changed. Proxmox
//     applies cores, memory and swap to a running container at once, without a restart. The root
//     filesystem is grown, never shrunk. A container is never moved.
//   - Ownership: a container is Mamela's when it carries the marker line with its declared name
//     (List), in a pool (or, named, where its declaration names it); a VM's marker is never taken
//     for a container's, nor a container's for a VM's. Restarting and stopping it are explicit
//     operations (reboot-lxc, stop-lxc).
//   - Deleting (delete-lxc, explicit, never planned): only a container Mamela adopted, inside the
//     boundary proper (in the pool, on the node, in the VMID range), exactly as it was observed (its
//     marker, its configuration's digest). It is shut down cleanly first (never forced: one that
//     does not stop is left as it is), then deleted with its volumes. A named container (a
//     production guest outside the pool) is never deleted by Mamela: a person deletes it by hand.
//
// A container is a node: mamelet can run in it later (it is not installed in it by Mamela).

// KindLXC is the resource kind of a container.
const KindLXC protocol.ResourceKind = "ProxmoxLXC"

// Operations of a container.
const (
	OpConfigureLXC protocol.Op = "configure-lxc"   // cores, memory, swap, start at boot (and its tag): applied at once
	OpGrowLXC      protocol.Op = "grow-lxc-rootfs" // grow its root filesystem
	OpStartLXC     protocol.Op = "start-lxc"
	OpShutdownLXC  protocol.Op = "shutdown-lxc" // a container declared stopped that runs: ask it to shut down

	// Never carried out (the manifest says why); a difference is shown and denied.
	OpShrinkLXC protocol.Op = "shrink-lxc-rootfs"
	OpMoveLXC   protocol.Op = "move-lxc"
	OpCreateLXC protocol.Op = "create-lxc"

	// Explicit: a person asks for each by name (mamela act).
	OpAdoptLXC  protocol.Op = "adopt-lxc"  // write this provider's marker line and the site's tag, nothing else
	OpRebootLXC protocol.Op = "reboot-lxc" // ask it to restart
	OpStopLXC   protocol.Op = "stop-lxc"   // stop it at once
	// Never planned, not even when its declaration is removed (it is not a removing operation, ADR
	// 0013 of Mamela): shut it down cleanly, then delete it and its volumes.
	OpDeleteLXC protocol.Op = "delete-lxc"
)

// Calls of containers.
var (
	getLXCConfig = protocol.Call{Method: "GET", Path: "/nodes/{node}/lxc/{vmid}/config"}
	// What each operation sends of the configuration: only what it changes.
	setLXCConfig = protocol.Call{Method: "PUT", Path: "/nodes/{node}/lxc/{vmid}/config", Form: []string{"cores", "memory", "swap", "onboot", "net0", "tags", "digest"}}
	setLXCMarker = protocol.Call{Method: "PUT", Path: setLXCConfig.Path, Form: []string{"description", "tags", "digest"}}
	resizeLXC    = protocol.Call{Method: "PUT", Path: "/nodes/{node}/lxc/{vmid}/resize", Form: []string{"disk", "size", "digest"}}
	startLXC     = protocol.Call{Method: "POST", Path: "/nodes/{node}/lxc/{vmid}/status/start"}
	shutdownLXC  = protocol.Call{Method: "POST", Path: "/nodes/{node}/lxc/{vmid}/status/shutdown"}
	rebootLXC    = protocol.Call{Method: "POST", Path: "/nodes/{node}/lxc/{vmid}/status/reboot"}
	stopLXC      = protocol.Call{Method: "POST", Path: "/nodes/{node}/lxc/{vmid}/status/stop"}
	// Deleting: a clean shutdown that waits (timeout) and is never forced (forceStop=0: one that
	// does not stop fails the task, and it is left as it is), then the delete, with its volumes
	// (destroy-unreferenced-disks) and out of the cluster's jobs (purge). Never force, which would
	// delete a running container.
	shutdownLXCWait = protocol.Call{Method: "POST", Path: shutdownLXC.Path, Form: []string{"timeout", "forceStop"}}
	deleteLXC       = protocol.Call{Method: "DELETE", Path: "/nodes/{node}/lxc/{vmid}", Query: []string{"purge", "destroy-unreferenced-disks"}}
)

// deleteShutdownTimeout is how long (seconds) deleting a running container waits for it to shut
// down cleanly before it gives up (and deletes nothing).
const deleteShutdownTimeout = 120

// lxcReads are what the kind lists containers with (and waits for tasks with).
var lxcReads = []protocol.Call{listVMs, getLXCConfig, getTask}

// The marker of a container is one line of its description, appended to what people wrote there:
// "Managed by Mamela (proxmox provider): container <name>. Do not edit this line."
const (
	lxcMarkerPrefix = "Managed by Mamela (proxmox provider): container "
	lxcMarkerSuffix = ". Do not edit this line."
	// mamelaMark starts every marker line of Mamela's (a VM's, a template's, the built-in
	// provider's, a container's).
	mamelaMark = "Managed by Mamela"
	// maxDescription is the longest description Proxmox VE keeps (its API schema's maxLength).
	maxDescription = 8192
)

// lxcName is what a name in a container's marker may be: a resource name of Mamela's.
var lxcName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,252}$`)

// LXCMarker is the marker line of the container declared with a name.
func LXCMarker(name string) string { return lxcMarkerPrefix + name + lxcMarkerSuffix }

// parseLXCMarker finds the container's marker line, wherever it is in the description: the name
// on it. There is none when no line is one, when one is malformed, or when there are several.
func parseLXCMarker(description string) (string, bool) {
	return parseLineMarker(lxcMarkerPrefix, description)
}

// parseLineMarker finds the marker line that starts with prefix (a container's, an existing VM's),
// wherever it is in the description: the name on it. There is none when no line is one, when one is
// malformed, or when there are several.
func parseLineMarker(prefix, description string) (string, bool) {
	var names []string
	for line := range strings.SplitSeq(description, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
		if !ok {
			continue
		}
		name, ok := strings.CutSuffix(rest, lxcMarkerSuffix)
		if !ok || !lxcName.MatchString(name) {
			return "", false
		}
		names = append(names, name)
	}
	if len(names) != 1 {
		return "", false
	}
	return names[0], true
}

// anyMark says whether a description carries a mark of Mamela's on any line: a marker of a VM, a
// template, the built-in provider or a container, whole or not.
func anyMark(description string) bool {
	for line := range strings.SplitSeq(description, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), mamelaMark) {
			return true
		}
	}
	return false
}

// withMarker is a description with the container's marker line appended: the description as it
// is, byte for byte, then the marker on a line of its own.
func withMarker(description, name string) string { return withLine(description, LXCMarker(name)) }

// withLine is a description with a marker line appended: the description as it is, byte for byte,
// then the line on a line of its own.
func withLine(description, line string) string {
	if description != "" && !strings.HasSuffix(description, "\n") {
		description += "\n"
	}
	return description + line + "\n"
}

// withTag is a container's tags with one more, unless it has it already; what it has is kept.
func withTag(tags []string, tag string) []string {
	if slices.Contains(tags, tag) {
		return slices.Clone(tags)
	}
	return append(slices.Clone(tags), tag)
}

// LXCSpec is a declared container: the site's boundary, the VMID of the container (made by hand)
// to adopt, and the values Mamela manages. A value that is omitted is not managed: Mamela never
// changes it, and it makes no difference. Its JSON is what the Pome's Proxmox.lxc writes (and
// Proxmox.named_lxc, with named).
type LXCSpec struct {
	Bridge  string `json:"bridge,omitempty" doc:"existing primary NIC bridge of a named guest; preserve MAC, VLAN, firewall and IPv6"`
	IPv4    string `json:"ipv4,omitempty" doc:"primary IPv4, dhcp or host CIDR via gateway; a VM uses existing cloud-init ipconfig0"`
	Node    string `json:"node" doc:"the Proxmox VE node the container is on"`
	Pool    string `json:"pool" doc:"the pool Mamela's token may change (the container is in it, unless named)"`
	Tag     string `json:"tag" doc:"the tag Mamela adds to the container's tags"`
	VMIDMin int64  `json:"vmidMin" doc:"the first VMID Mamela may use"`
	VMIDMax int64  `json:"vmidMax" doc:"the last VMID Mamela may use"`
	VMID    int64  `json:"vmid" doc:"the VMID of the existing container to adopt (made by hand; Mamela creates none)"`
	// Named: an existing container outside the pool and the VMID range, on Node, that the
	// operator names in the guard's settings ([[provider.proxmox.guard.named]]); adopted where it
	// is, never moved into the pool. The guard blocks every change of one the settings do not name.
	Named bool `json:"named,omitzero" doc:"outside the pool and the VMIDs: a container the guard's settings name ([[provider.proxmox.guard.named]]), adopted where it is"`
	// The managed values: nil when not managed.
	Cores     *int64 `json:"cores,omitzero" doc:"its cores (not managed when omitted)"`
	MemoryMib *int64 `json:"memoryMib,omitzero" doc:"its memory in MiB (not managed when omitted)"`
	SwapMib   *int64 `json:"swapMib,omitzero" doc:"its swap in MiB (not managed when omitted)"`
	RootfsGib *int64 `json:"rootfsGib,omitzero" doc:"its root filesystem in GiB, only ever grown (not managed when omitted)"`
	Onboot    *bool  `json:"onboot,omitzero" doc:"start it when the node boots (not managed when omitted)"`
	Power     string `json:"power,omitempty" values:"running|stopped" doc:"keep it running or stopped (not managed when omitted)"`
}

func lxcSpec(v jsontext.Value) (LXCSpec, error) {
	var s LXCSpec
	if err := json.Unmarshal(v, &s, json.RejectUnknownMembers(true)); err != nil {
		return s, err
	}
	switch {
	case s.Node == "" || s.Pool == "" || s.Tag == "":
		return s, errors.New("node, pool and tag are required")
	case s.VMIDMin < 100 || s.VMIDMax < s.VMIDMin || s.VMIDMax > 999999999:
		return s, fmt.Errorf("VMID range %d..%d is not a Proxmox VMID range", s.VMIDMin, s.VMIDMax)
	case s.Named && s.inRange(s.VMID):
		return s, fmt.Errorf("vmid %d is in the declared VMIDs %d..%d: a container there is inside the boundary by its pool; declare it "+
			"with Proxmox.lxc (in pool %s), not named", s.VMID, s.VMIDMin, s.VMIDMax, s.Pool)
	case s.Named && (s.VMID < 100 || s.VMID > 999999999):
		return s, fmt.Errorf("vmid %d is not a Proxmox VMID", s.VMID)
	case !s.Named && !s.inRange(s.VMID):
		return s, fmt.Errorf("vmid %d is outside the declared VMIDs %d..%d: Mamela adopts only a container inside its boundary "+
			"(a VMID cannot be changed in place: restore a backup of the container to a free VMID of the range, in pool %s, and declare that; "+
			"or, to adopt it where it is, name it in [provider.proxmox.guard] ([[provider.proxmox.guard.named]]) and declare it with Proxmox.named_lxc)",
			s.VMID, s.VMIDMin, s.VMIDMax, s.Pool)
	case s.Cores != nil && *s.Cores < 1:
		return s, errors.New("cores must be 1 or more")
	case s.MemoryMib != nil && *s.MemoryMib < 16:
		return s, errors.New("memoryMib must be 16 or more (Proxmox's least)")
	case s.SwapMib != nil && *s.SwapMib < 0:
		return s, errors.New("swapMib must not be negative")
	case s.RootfsGib != nil && *s.RootfsGib < 1:
		return s, errors.New("rootfsGib must be 1 or more")
	case s.Power != "" && s.Power != "running" && s.Power != "stopped":
		return s, fmt.Errorf("power %q is not running or stopped", s.Power)
	}
	return s, validNetwork(s.Named, s.Bridge, s.IPv4)
}

func (s LXCSpec) inRange(vmid int64) bool { return vmid >= s.VMIDMin && vmid <= s.VMIDMax }

// misplaced says how a container (its observed IDs, the pool it is in) is not where its declaration
// puts it ("" when it is), apart from its VMID: on the node, in the pool and in the range; or,
// named, on the node and out of the pool (where the pool's grants would reach it beyond what its
// name gives).
func (s LXCSpec) misplaced(id map[string]string, observedPool string) string {
	if !s.Named {
		return movedFrom(s.Node, s.Pool, s.VMIDMin, s.VMIDMax, id, observedPool)
	}
	var out []string
	if id["node"] != s.Node {
		out = append(out, fmt.Sprintf("it is on node %s, named on %s", id["node"], s.Node))
	}
	if observedPool == s.Pool {
		out = append(out, fmt.Sprintf("it is in pool %s with a VMID outside %d..%d: a named container stays out of the pool", s.Pool, s.VMIDMin, s.VMIDMax))
	}
	return strings.Join(out, "; ")
}

// LXCState is what is observed of a container.
type LXCState struct {
	Net0 string `json:"net0,omitempty"`

	Cores         int64    `json:"cores,omitzero"` // 0: all of the node's (none set)
	MemoryMiB     int64    `json:"memoryMiB,omitzero"`
	SwapMiB       int64    `json:"swapMiB,omitzero"`
	RootfsGiB     int64    `json:"rootfsGiB,omitzero"`
	RootfsStorage string   `json:"rootfsStorage,omitempty"`
	Onboot        bool     `json:"onboot,omitzero"`
	Running       bool     `json:"running,omitzero"`
	Pool          string   `json:"pool,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Tagged        bool     `json:"tagged,omitzero"` // it has the declared tag
	// Description is, for a container to adopt only, its description: adopting it appends the
	// marker to it.
	Description string `json:"description,omitempty"`
	// Missing is, for a declared container that is not there to adopt, what is at its VMID.
	Missing string `json:"missing,omitempty"`
	// Protection and Lock are what Proxmox refuses to delete a container with (deleting it checks
	// them before it shuts it down): its protection, and a lock (a backup, a snapshot, a migration).
	Protection bool   `json:"protection,omitzero"`
	Lock       string `json:"lock,omitempty"`
	// Uptime is what List read, for the observed node; it is not reported in the state.
	Uptime int64 `json:"uptime,omitzero"`
}

// ctConfig is what is read of a container's configuration.
type ctConfig struct {
	Net0                          string
	Digest, Description, Hostname string
	Cores, MemoryMiB, SwapMiB     int64
	Rootfs                        string
	RootfsGiB                     int64
	Onboot, Template, Protection  bool
	Lock                          string
	Tags                          []string
}

// UnmarshalJSON reads what it needs of a container's configuration ("rootfs":
// "local-lvm:vm-7005-disk-0,size=8G"): numbers may come as strings; memory and swap are 512 MiB
// when not set (Proxmox's defaults), and no cores is all of the node's.
func (c *ctConfig) UnmarshalJSON(b []byte) error {
	raw, err := readConfig(b)
	if err != nil {
		return err
	}
	c.Digest, c.Description, c.Hostname = raw.text("digest"), raw.text("description"), raw.text("hostname")
	c.Cores, c.MemoryMiB, c.SwapMiB = raw.num("cores"), raw.num("memory"), raw.num("swap")
	if !raw.has("memory") {
		c.MemoryMiB = 512
	}
	if !raw.has("swap") {
		c.SwapMiB = 512
	}
	c.Net0 = raw.text("net0")
	c.Rootfs = raw.text("rootfs")
	c.RootfsGiB = diskBytes(c.Rootfs) >> 30
	c.Onboot = raw.text("onboot") == "1" || raw.text("onboot") == "true"
	c.Template = raw.text("template") == "1"
	c.Protection = raw.text("protection") == "1"
	c.Lock = raw.text("lock")
	c.Tags = splitTags(raw.text("tags"))
	return nil
}

func containerConfig(c *kit.Client, node string, vmid int64) (ctConfig, error) {
	var cfg ctConfig
	err := get(c, getLXCConfig, ids(node, vmid), nil, &cfg)
	return cfg, err
}

// lxcKind is the kind ProxmoxLXC.
type lxcKind struct{ run *run }

func (*lxcKind) Kind() protocol.ResourceKind { return KindLXC }
func (*lxcKind) IsNode() bool                { return true }
func (*lxcKind) Spec() any                   { return LXCSpec{} }
func (*lxcKind) Reads() []protocol.Call      { return lxcReads }

func (*lxcKind) Doc() string {
	return "A container (LXC) on Proxmox VE that a person made, which Mamela manages once adopted (adopt-lxc): only the values\n" +
		"declared; an omitted value is never changed. Mamela never creates or moves a container, and never shrinks its disk; it\n" +
		"deletes one only when a person asks (delete-lxc), never for a removed declaration, and never a named one.\n" +
		"One outside the pool and the VMIDs is declared named, on its node, and named in the guard's settings too."
}

func (*lxcKind) Operations() []protocol.Operation {
	return []protocol.Operation{
		// configure-lxc stays for a container that manages nothing: it puts back a tag a person
		// removed. Its cores, memory and swap are changed only when declared.
		kit.Op(OpConfigureLXC, needs(onlyIf(atGuest("VM.Config.CPU"), declares("cores")),
			onlyIf(atGuest("VM.Config.Memory"), declares("memoryMib"), declares("swapMib")), onlyIf(atGuest("VM.Config.Network"), declares("bridge")), onlyIf(atBridge("SDN.Use"), declares("bridge")), atGuest("VM.Config.Options")), setLXCConfig),
		reachedIf(kit.Op(OpGrowLXC, needs(atGuest("VM.Config.Disk"), atStorage("diskStorage", "Datastore.AllocateSpace")), resizeLXC), declares("rootfsGib")),
		reachedIf(kit.Op(OpStartLXC, atGuest("VM.PowerMgmt"), startLXC), says("power", "running")),
		reachedIf(kit.Op(OpShutdownLXC, atGuest("VM.PowerMgmt"), shutdownLXC), says("power", "stopped")),
		kit.Unsupported(opUnsafeNetwork, networkHint),
		kit.Unsupported(OpShrinkLXC, "shrinking a container's root filesystem can destroy data (Proxmox refuses it too)"),
		kit.Unsupported(OpMoveLXC, "Mamela never moves a container to another node, pool or VMID: migrate it by hand (pct migrate) and declare "+
			"where it is, or declare it where it is"),
		kit.Unsupported(OpCreateLXC, "Mamela does not create containers: it adopts one a person made (declare its VMID, then adopt-lxc)"),
		kit.ExplicitOp(OpRebootLXC, atGuest("VM.PowerMgmt"), rebootLXC),
		kit.ExplicitOp(OpStopLXC, atGuest("VM.PowerMgmt"), stopLXC),
		kit.AdoptOp(OpAdoptLXC, atGuest("VM.Config.Options"), setLXCMarker),
		// Explicit, not removing (kit.RemoveOp): a container is never deleted because its
		// declaration is removed. Never on a named container (NamedPrivileges leaves it out; the
		// manifest says so, and Mamela refuses to ask for it).
		reachedIf(kit.ExplicitOp(OpDeleteLXC, atPool("VM.PowerMgmt", "VM.Allocate"), shutdownLXCWait, deleteLXC), says("named", "false", "null")),
	}
}

// List is every container in a pool, or named by a declaration of the observation where it is
// (its node and VMID), that carries this provider's container marker. A template is never one (it
// is not a container that runs).
func (k *lxcKind) List(c *kit.Client) ([]kit.Object, error) {
	rd := k.run.reader(c)
	cts, err := rd.containers()
	if err != nil {
		return nil, err
	}
	var out []kit.Object
	for _, vmid := range slices.Sorted(maps.Keys(cts)) {
		g := cts[vmid]
		if g.Pool == "" && k.run.named[vmid] != g.Node || g.Template == 1 {
			continue
		}
		cfg, err := rd.ct(g.Node, vmid)
		if err != nil {
			return nil, err
		}
		if name, ok := parseLXCMarker(cfg.Description); ok && !cfg.Template {
			out = append(out, lxcObject(g, cfg, name))
		}
	}
	return out, nil
}

func lxcObject(g resource, cfg ctConfig, name string) kit.Object {
	running := g.Status == "running"
	st := LXCState{Net0: cfg.Net0, Cores: cfg.Cores, MemoryMiB: cfg.MemoryMiB, SwapMiB: cfg.SwapMiB, RootfsGiB: cfg.RootfsGiB,
		RootfsStorage: diskStorage(cfg.Rootfs), Onboot: cfg.Onboot, Running: running, Pool: g.Pool, Tags: cfg.Tags,
		Protection: cfg.Protection, Lock: cfg.Lock}
	if running {
		st.Uptime = g.Uptime
	}
	return kit.Object{Name: name, IDs: ids(g.Node, g.VMID), Version: cfg.Digest, State: st}
}

// Adopts implements kit.Adopter: a declaration names the container it adopts by its VMID, on its
// node.
func (*lxcKind) Adopts(r protocol.Resource) (map[string]string, error) {
	s, err := lxcSpec(r.Spec)
	if err != nil {
		return nil, err
	}
	return ids(s.Node, s.VMID), nil
}

// Find implements kit.Finder: the container with the VMID on the node, if it is a container (lxc,
// not a template) that carries no mark of Mamela's. Whether it is inside the declared boundary is
// the declaration's (claim).
func (k *lxcKind) Find(c *kit.Client, id map[string]string) (*kit.Object, error) {
	vmid, err := strconv.ParseInt(id["vmid"], 10, 64)
	if err != nil || id["node"] == "" {
		return nil, nil
	}
	rd := k.run.reader(c)
	cts, err := rd.containers()
	if err != nil {
		return nil, err
	}
	g, ok := cts[vmid]
	if !ok || g.Node != id["node"] || g.Template == 1 {
		return nil, nil
	}
	cfg, err := rd.ct(g.Node, vmid)
	if err != nil || anyMark(cfg.Description) || cfg.Template {
		return nil, err
	}
	x := lxcObject(g, cfg, g.Name)
	st := x.State.(LXCState)
	st.Description = cfg.Description
	x.State, x.Adoptable = st, true
	return &x, nil
}

// claim makes what kit observed of a container what Mamela is told: a node with its state, owned
// with its marker (tagged or not: a missing tag is put back), or adoptable only inside the
// declared boundary (node, pool, VMID range, the declared VMID; named: node, out of the pool, the
// declared VMID).
func (k *lxcKind) claim(o *protocol.Observed, r *protocol.Resource) error {
	if !o.Exists {
		return nil
	}
	var st LXCState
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
		s, err := lxcSpec(r.Spec)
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

// Missing says what is at a declared container's VMID when there is no container to adopt there:
// Mamela does not create one, and the plan says why.
func (k *lxcKind) Missing(c *kit.Client, r protocol.Resource) (any, error) {
	s, err := lxcSpec(r.Spec)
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
		why = fmt.Sprintf("no container has VMID %d among the guests Mamela's token sees: a named container is seen once [provider.proxmox.guard] "+
			"names it ([[provider.proxmox.guard.named]]: node %q, vmid %d, type \"lxc\") and the bootstrap script has run again (it grants "+
			"VM.Audit on /vms/%d)", s.VMID, s.Node, s.VMID, s.VMID)
	case !ok:
		why = fmt.Sprintf("no container has VMID %d (among the guests Mamela's token sees: those of pool %s)", s.VMID, s.Pool)
	case g.Type != "lxc" && s.Named:
		why = fmt.Sprintf("VMID %d is a VM (qemu), not a container: declare it with Proxmox.named_vm (a ProxmoxExistingVM, named in "+
			"[[provider.proxmox.guard.named]] with type \"qemu\")", s.VMID)
	case g.Type != "lxc":
		why = fmt.Sprintf("VMID %d is a VM (qemu), not a container: declare it as a ProxmoxVM (one Mamela made or imported) or a "+
			"ProxmoxExistingVM (one to adopt by its VMID)", s.VMID)
	case g.Node != s.Node && s.Named:
		why = fmt.Sprintf("container %d is on node %s, and the declaration names it on %s (was it migrated?): declare and name it where it is, "+
			"in the declaration and in [provider.proxmox.guard] (Mamela never moves a container)", s.VMID, g.Node, s.Node)
	case g.Node != s.Node:
		why = fmt.Sprintf("container %d is on node %s, and the declaration puts it on %s: declare it where it is (Mamela never moves a container)",
			s.VMID, g.Node, s.Node)
	case g.Template == 1:
		why = fmt.Sprintf("container %d is a template, not a container that runs", s.VMID)
	default:
		cfg, err := rd.ct(g.Node, s.VMID)
		if err != nil {
			return nil, err
		}
		switch name, ok := parseLXCMarker(cfg.Description); {
		case ok && name != r.Name:
			why = fmt.Sprintf("container %d is Mamela's already, for ProxmoxLXC %s (its marker): a container is one declaration's; "+
				"remove one of the two declarations", s.VMID, name)
		case ok:
			why = fmt.Sprintf("container %d carries this declaration's marker, and it is in no pool (pool %q): put it back in pool %s",
				s.VMID, g.Pool, s.Pool)
		case anyMark(cfg.Description):
			why = fmt.Sprintf("container %d carries a mark of Mamela's that is not a container's marker (in its description): "+
				"it is not one to adopt as it is; remove that line by hand if Mamela never managed it", s.VMID)
		case cfg.Template:
			why = fmt.Sprintf("container %d is a template, not a container that runs", s.VMID)
		default:
			why = fmt.Sprintf("container %d is not one to adopt", s.VMID)
		}
	}
	return LXCState{Missing: why}, nil
}

// Diff implements kit.Kind: the changes of a container Mamela has, and the same changes, as
// previews, for one to adopt (except the tag, which adopting writes).
func (k *lxcKind) Diff(d kit.Desired) ([]protocol.Change, error) {
	r, o := d.Resource, d.Observed
	s, err := lxcSpec(r.Spec)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.ID, err)
	}
	var st LXCState
	if err := decodeState(o, &st); err != nil {
		return nil, err
	}
	switch {
	case !o.Exists:
		why := st.Missing
		if why == "" {
			why = fmt.Sprintf("no container with VMID %d is there to adopt", s.VMID)
		}
		return []protocol.Change{{Resource: r.ID, Kind: KindLXC, Op: OpCreateLXC,
			Reasons: []string{why + "; Mamela does not create containers: it adopts one that exists (adopt-lxc)"}}}, nil
	case o.Adoptable:
		return lxcChanges(r, s, o, st, true), nil
	case !o.Owned && !o.Unfinished:
		return nil, nil // not Mamela's: nothing is planned for it
	}
	return lxcChanges(r, s, o, st, false), nil
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// lxcChanges are the changes that make a container what its declaration says: one change of its
// configuration at a time (each needs the version it was planned on: the root filesystem first,
// then the rest), and its power, late. A preview (a container to adopt) has every change of its
// configuration, and not its tag.
func lxcChanges(r protocol.Resource, s LXCSpec, o protocol.Observed, st LXCState, preview bool) []protocol.Change {
	id := map[string]string{"node": o.IDs["node"], "vmid": o.IDs["vmid"]}
	var out []protocol.Change
	unsupported := func(op protocol.Op, why string) {
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindLXC, Op: op, IDs: id, Reasons: []string{why}})
	}
	moved := s.misplaced(id, st.Pool)
	if want := strconv.FormatInt(s.VMID, 10); id["vmid"] != want {
		moved = strings.Join(slices.DeleteFunc([]string{moved, fmt.Sprintf("its VMID %s is not the declared %s", id["vmid"], want)},
			func(x string) bool { return x == "" }), "; ")
	}
	if moved != "" {
		unsupported(OpMoveLXC, moved)
		return out
	}

	params, netErr := networkParams(false, st.Net0, "", s.Bridge, s.IPv4)
	if netErr != nil {
		unsupported(opUnsafeNetwork, netErr.Error())
		return out
	}
	var why []string
	if len(params) > 0 {
		why = append(why, networkReason(false))
	}
	live := false
	if s.Cores != nil && *s.Cores != st.Cores {
		was := strconv.FormatInt(st.Cores, 10)
		if st.Cores == 0 {
			was = "all of the node's"
		}
		params["cores"] = []string{strconv.FormatInt(*s.Cores, 10)}
		why, live = append(why, fmt.Sprintf("cores %s -> %d", was, *s.Cores)), true
	}
	if s.MemoryMib != nil && *s.MemoryMib != st.MemoryMiB {
		params["memory"] = []string{strconv.FormatInt(*s.MemoryMib, 10)}
		why, live = append(why, fmt.Sprintf("memory %d -> %d MiB", st.MemoryMiB, *s.MemoryMib)), true
		if st.Running && *s.MemoryMib < st.MemoryMiB {
			why = append(why, "less memory for a running container: if it uses more, its kernel reclaims memory and may stop processes in it")
		}
	}
	if s.SwapMib != nil && *s.SwapMib != st.SwapMiB {
		params["swap"] = []string{strconv.FormatInt(*s.SwapMib, 10)}
		why, live = append(why, fmt.Sprintf("swap %d -> %d MiB", st.SwapMiB, *s.SwapMib)), true
	}
	if s.Onboot != nil && *s.Onboot != st.Onboot {
		params["onboot"] = []string{boolText(*s.Onboot)}
		why = append(why, fmt.Sprintf("start at boot %s -> %s", onOff(st.Onboot), onOff(*s.Onboot)))
	}
	if !preview && !st.Tagged {
		tags := withTag(st.Tags, s.Tag)
		params["tags"] = []string{strings.Join(tags, ";")}
		why = append(why, fmt.Sprintf("tag it %s again (its tags %v are kept)", s.Tag, st.Tags))
	}
	var configure, grow *protocol.Change
	if len(params) > 0 {
		params["digest"] = []string{o.Version}
		if live && st.Running {
			why = append(why, "Proxmox applies cores, memory and swap to the running container at once: it is not restarted")
		}
		configure = &protocol.Change{Resource: r.ID, Kind: KindLXC, Op: OpConfigureLXC, IDs: id, Precondition: o.Version, Reasons: why,
			Requests: []protocol.Approved{req(setLXCConfig, params)}}
	}
	if s.RootfsGib != nil && *s.RootfsGib > st.RootfsGiB {
		reasons := []string{fmt.Sprintf("root filesystem %d -> %d GiB, grown in place (a running container keeps running)", st.RootfsGiB, *s.RootfsGib)}
		if configure != nil && !preview {
			// The rest is shown too (an observe-only container's plan shows every difference), though
			// it is the next plan's change: each change is based on the configuration it was planned on.
			var next []string
			for _, w := range configure.Reasons {
				if !strings.HasPrefix(w, "Proxmox applies") {
					next = append(next, w)
				}
			}
			reasons = append(reasons, "then, in the next plan (each change is based on the configuration it was planned on): "+strings.Join(next, "; "))
		}
		grow = &protocol.Change{Resource: r.ID, Kind: KindLXC, Op: OpGrowLXC, IDs: id, Precondition: o.Version, Reasons: reasons,
			Requests: []protocol.Approved{req(resizeLXC, map[string][]string{"disk": {"rootfs"}, "size": {fmt.Sprintf("%dG", *s.RootfsGib)},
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
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindLXC, Op: OpStartLXC, IDs: id, Late: true,
			Requests: []protocol.Approved{req(startLXC, nil)}, Reasons: []string{"start it, as declared (running)"}})
	case s.Power == "stopped" && st.Running:
		out = append(out, protocol.Change{Resource: r.ID, Kind: KindLXC, Op: OpShutdownLXC, IDs: id, Late: true,
			Requests: []protocol.Approved{req(shutdownLXC, nil)},
			Reasons:  []string{"shut it down, as declared (stopped): it is asked to stop its processes; one that does not is stopped by hand (stop-lxc)"}})
	}
	if s.RootfsGib != nil && *s.RootfsGib < st.RootfsGiB {
		unsupported(OpShrinkLXC, fmt.Sprintf("root filesystem %d -> %d GiB", st.RootfsGiB, *s.RootfsGib))
	}
	return out
}

// Prepare implements kit.Explicit: adopt-lxc, reboot-lxc, stop-lxc and delete-lxc, from what was
// observed.
func (*lxcKind) Prepare(op protocol.Op, o protocol.Observed, desired *protocol.Resource) (protocol.Change, error) {
	var st LXCState
	if err := decodeState(o, &st); err != nil {
		return protocol.Change{}, err
	}
	vmid := o.IDs["vmid"]
	c := protocol.Change{Resource: o.ID, Kind: o.Kind, Op: op, IDs: map[string]string{"node": o.IDs["node"], "vmid": vmid}}
	switch op {
	case OpAdoptLXC:
		return prepareAdoptLXC(c, o, st, desired)
	case OpDeleteLXC:
		return prepareDeleteLXC(c, o, st, desired)
	case OpRebootLXC, OpStopLXC:
		switch {
		case !o.Owned:
			return protocol.Change{}, fmt.Errorf("%s: container %s is not Mamela's (adopt it first: adopt-lxc); nothing was done", o.ID, vmid)
		case !st.Running && op == OpRebootLXC:
			return protocol.Change{}, fmt.Errorf("%s: container %s is stopped; nothing to restart (declare it running, or start it by hand)", o.ID, vmid)
		case !st.Running:
			return protocol.Change{}, fmt.Errorf("%s: container %s is stopped already", o.ID, vmid)
		}
		if op == OpRebootLXC {
			c.Requests = []protocol.Approved{req(rebootLXC, nil)}
			c.Reasons = []string{fmt.Sprintf("ask container %s (%s) to restart: its processes are stopped and it starts again", vmid, o.Name)}
		} else {
			c.Requests = []protocol.Approved{req(stopLXC, nil)}
			c.Reasons = []string{fmt.Sprintf("stop container %s (%s) at once (as pulling its power: what its processes did not save is lost); "+
				"a container declared running is started again by the next plan (declare it stopped to keep it so)", vmid, o.Name)}
		}
		return c, nil
	}
	return protocol.Change{}, fmt.Errorf("%s is not an explicit operation of a container (it has %s, %s, %s, %s)", op, OpAdoptLXC, OpRebootLXC,
		OpStopLXC, OpDeleteLXC)
}

// namedNeverDeleted says why Mamela never deletes a named container, and how a person deletes one.
func namedNeverDeleted(vmid, name, node string) string {
	return fmt.Sprintf("container %s (%s) is a named guest: a production guest outside the pool that the operator named into the boundary "+
		"([[provider.proxmox.guard.named]], Proxmox.named_lxc), and Mamela never deletes one. To delete it, a person does it by hand: back it up "+
		"(vzdump %s), remove its declaration and its [[provider.proxmox.guard.named]] entry, run the bootstrap script again (it takes the grant "+
		"on /vms/%s away), then on node %s run pct shutdown %s and pct destroy %s", vmid, name, vmid, vmid, node, vmid, vmid)
}

// prepareDeleteLXC is the change that deletes a container Mamela adopted: shut it down cleanly if it
// runs (waiting deleteShutdownTimeout seconds, never forced), then delete it with its volumes, out of
// the cluster's jobs (purge). It is based on the container observed (its marker and its
// configuration's digest: Done checks both right before each request), and refused, with nothing
// sent, for a container Mamela does not have, one outside the boundary proper (in a pool, and, when
// declared, where its declaration puts it), a named one, and one Proxmox would refuse to delete
// (protected, locked) once it had been shut down.
func prepareDeleteLXC(c protocol.Change, o protocol.Observed, st LXCState, desired *protocol.Resource) (protocol.Change, error) {
	vmid, node := o.IDs["vmid"], o.IDs["node"]
	if !o.Owned {
		return protocol.Change{}, fmt.Errorf("%s: container %s is not Mamela's: Mamela deletes only a container it adopted (adopt-lxc: its marker "+
			"line with this name, and Mamela's record); nothing was done", o.ID, vmid)
	}
	var refuse []string
	if desired != nil {
		s, err := lxcSpec(desired.Spec)
		if err != nil {
			return protocol.Change{}, fmt.Errorf("%s: %w", o.ID, err)
		}
		if s.Named {
			return protocol.Change{}, fmt.Errorf("%s: %s; nothing was done", o.ID, namedNeverDeleted(vmid, o.Name, node))
		}
		if moved := s.misplaced(o.IDs, st.Pool); moved != "" {
			refuse = append(refuse, moved+" (Mamela deletes only what is inside its boundary)")
		}
		if vmid != strconv.FormatInt(s.VMID, 10) {
			refuse = append(refuse, fmt.Sprintf("its VMID is not the declared %d", s.VMID))
		}
	}
	if st.Pool == "" {
		// Outside every pool: a named container (its declaration removed), never one to delete.
		refuse = append(refuse, "it is in no pool: Mamela deletes only a container in its pool (a named container, outside the pool, "+
			"is never deleted by Mamela: a person deletes it by hand, pct destroy "+vmid+" on node "+node+")")
	}
	if st.Protection {
		refuse = append(refuse, "its protection is on (Proxmox refuses to delete it, and a person turned it on so that it is not deleted): "+
			"if it is to be deleted, a person turns it off first (pct set "+vmid+" --protection 0)")
	}
	if st.Lock != "" {
		refuse = append(refuse, fmt.Sprintf("it is locked (%s: a backup, a snapshot or a migration runs, or one was interrupted): wait until "+
			"it is unlocked, then prepare again", st.Lock))
	}
	if len(refuse) > 0 {
		return protocol.Change{}, fmt.Errorf("%s: container %s cannot be deleted: %s; nothing was done", o.ID, vmid, strings.Join(refuse, "; "))
	}
	c.Precondition = o.Version
	if st.Running {
		c.Requests = append(c.Requests, req(shutdownLXCWait, map[string][]string{
			"timeout": {strconv.Itoa(deleteShutdownTimeout)}, "forceStop": {"0"}}))
		c.Reasons = append(c.Reasons, fmt.Sprintf("shut container %s (%s) down first: it is asked to stop its processes, and waited for up to %d s; "+
			"it is never forced: one that does not stop fails the operation, and nothing is deleted (find out why; stop-lxc stops it at once, "+
			"then delete-lxc again)", vmid, o.Name, deleteShutdownTimeout))
	}
	c.Requests = append(c.Requests, req(deleteLXC, map[string][]string{"purge": {"1"}, "destroy-unreferenced-disks": {"1"}}))
	c.Reasons = append(c.Reasons,
		fmt.Sprintf("delete container %s (%s) on node %s and its volumes (its root filesystem, its mount points, and every unreferenced "+
			"disk with VMID %s on the storages): their data is lost, and no backup is made (back it up first: vzdump %s)", vmid, o.Name, node, vmid, vmid),
		fmt.Sprintf("purge: Proxmox also takes VMID %s out of the cluster's backup jobs (a job that names only this container is deleted), "+
			"replication jobs and HA resources; its permissions and firewall rules go with it", vmid),
		fmt.Sprintf("only this container, as observed: right before each request, VMID %s on %s must still be a container (not a template) "+
			"carrying the marker of %s, with the configuration digest observed (%s); otherwise nothing is sent. A container already gone "+
			"counts as deleted (a retry sends nothing)", vmid, node, o.Name, o.Version))
	return c, nil
}

// prepareAdoptLXC is the change that takes over a container: append this provider's marker line to
// its description and the tag to its tags, based on the configuration observed (its digest).
// Nothing else of it changes, and it is not restarted. It is refused, with nothing sent, for a
// container outside the declared boundary or one that carries a mark of Mamela's.
func prepareAdoptLXC(c protocol.Change, o protocol.Observed, st LXCState, desired *protocol.Resource) (protocol.Change, error) {
	vmid := o.IDs["vmid"]
	if !o.Adoptable || desired == nil {
		return protocol.Change{}, fmt.Errorf("%s: only a declared container observed as one to adopt (its VMID declared, inside the boundary, "+
			"without a mark of Mamela's) can be adopted; container %s is not; nothing was done", o.ID, vmid)
	}
	s, err := lxcSpec(desired.Spec)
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
	if name, ok := parseLXCMarker(LXCMarker(o.Name)); !ok || name != o.Name {
		refuse = append(refuse, fmt.Sprintf("its name %q cannot be written into the marker", o.Name))
	}
	description := withMarker(st.Description, o.Name)
	if len(description) > maxDescription {
		refuse = append(refuse, fmt.Sprintf("its description would be %d bytes with the marker, and Proxmox keeps at most %d: shorten it first",
			len(description), maxDescription))
	}
	if len(refuse) > 0 {
		return protocol.Change{}, fmt.Errorf("%s: container %s cannot be adopted: %s; nothing was done", o.ID, vmid, strings.Join(refuse, "; "))
	}
	tags := withTag(st.Tags, s.Tag)
	c.Precondition = o.Version
	c.Requests = []protocol.Approved{req(setLXCMarker, map[string][]string{"description": {description}, "tags": {strings.Join(tags, ";")},
		"digest": {o.Version}})}
	c.Reasons = []string{fmt.Sprintf("take over container %s (%s): append this provider's marker line to its description and tag %s to its tags "+
		"(what is there stays: tags %v); nothing else of it changes, and it is not restarted", vmid, o.Name, s.Tag, st.Tags)}
	return c, nil
}

// container reads the container a change names: it must be a container on the change's node.
func container(c *kit.Client, ch protocol.Change) (resource, ctConfig, bool, error) {
	node, vmid, err := target(ch)
	if err != nil {
		return resource{}, ctConfig{}, false, err
	}
	gs, err := guests(c)
	if err != nil {
		return resource{}, ctConfig{}, false, err
	}
	g, ok := gs[vmid]
	if !ok || g.Type != "lxc" || g.Node != node {
		return g, ctConfig{}, false, nil
	}
	cfg, err := containerConfig(c, node, vmid)
	return g, cfg, err == nil, err
}

// mine says whether a container carries the marker of the change's resource.
func mine(ch protocol.Change, cfg ctConfig) bool {
	name, ok := parseLXCMarker(cfg.Description)
	return ok && name == nameOf(ch.Resource)
}

// Done implements kit.Kind: whether an approved request is in effect already. Right before sending,
// it makes sure the VMID is still the container the change was made for: the one to adopt (no
// mark of Mamela's, the configuration observed), or the one that carries its marker.
func (*lxcKind) Done(c *kit.Client, ch protocol.Change, a protocol.Approved) (bool, error) {
	if ch.Op == OpDeleteLXC {
		return deleteDone(c, ch, a)
	}
	g, cfg, found, err := container(c, ch)
	switch {
	case err != nil:
		return false, err
	case !found:
		return false, fmt.Errorf("VMID %s on %s is not a container any more; nothing was done, observe and plan again", ch.IDs["vmid"], ch.IDs["node"])
	}
	vmid := ch.IDs["vmid"]
	if ch.Op == OpAdoptLXC {
		switch {
		case mine(ch, cfg) && hasTags(cfg.Tags, a.Params["tags"]):
			return true, nil // an earlier apply adopted it
		case anyMark(cfg.Description):
			return false, fmt.Errorf("container %s carries a mark of Mamela's now; nothing was done, observe and prepare again", vmid)
		case cfg.Template || g.Template == 1:
			return false, fmt.Errorf("container %s is a template now; nothing was done", vmid)
		case ch.Precondition == "" || cfg.Digest != ch.Precondition:
			return false, fmt.Errorf("container %s's configuration changed since it was prepared; nothing was done, prepare again", vmid)
		}
		return false, nil
	}
	if !mine(ch, cfg) {
		return false, fmt.Errorf("container %s is not %s's any more (its marker differs); nothing was done, observe and plan again", vmid, nameOf(ch.Resource))
	}
	if inEffect(g, cfg, a) {
		return true, nil
	}
	return false, networkReady(g.Status, cfg.Digest, ch, a)
}

// deleteDone is Done for delete-lxc. A VMID no guest has any more is the container deleted (by an
// earlier apply whose answer was lost, or by hand): both requests are done, and nothing is sent.
// Otherwise the container must still be exactly the one observed, right before each request: a
// container (not a template) on the change's node, in a pool, carrying the marker of the change's
// resource, with the configuration's digest the change was prepared on, and neither protected nor
// locked (Proxmox would refuse to delete it, after it was shut down). Anything else fails with
// nothing sent.
func deleteDone(c *kit.Client, ch protocol.Change, a protocol.Approved) (bool, error) {
	node, vmid, err := target(ch)
	if err != nil {
		return false, err
	}
	gs, err := guests(c)
	if err != nil {
		return false, err
	}
	g, ok := gs[vmid]
	if !ok {
		return true, nil // gone: deleted
	}
	name := nameOf(ch.Resource)
	// Whatever fails here, the container is there: it was not deleted, and nothing more is sent.
	const kept = "it was not deleted, and nothing more was sent"
	switch {
	case g.Type != "lxc":
		return false, fmt.Errorf("VMID %d is a VM (qemu) now, not container %s: %s", vmid, name, kept)
	case g.Node != node:
		return false, fmt.Errorf("container %d is on node %s now, not %s (was it migrated?): %s; observe and prepare again", vmid, g.Node, node, kept)
	case g.Pool == "":
		return false, fmt.Errorf("container %d is in no pool now (Mamela deletes only a container in its pool): %s", vmid, kept)
	}
	cfg, err := containerConfig(c, node, vmid)
	if err != nil {
		return false, err
	}
	switch {
	case !mine(ch, cfg):
		return false, fmt.Errorf("container %d is not %s's any more (its marker differs or is gone): %s; observe and prepare again", vmid, name, kept)
	case cfg.Template || g.Template == 1:
		return false, fmt.Errorf("container %d is a template now: %s", vmid, kept)
	case ch.Precondition == "" || cfg.Digest != ch.Precondition:
		return false, fmt.Errorf("container %d's configuration changed since it was prepared (digest %s, prepared on %s), so it may not be the "+
			"container that was confirmed: %s; observe and prepare again", vmid, cfg.Digest, ch.Precondition, kept)
	case cfg.Protection:
		return false, fmt.Errorf("container %d is protected now (Proxmox refuses to delete it): %s", vmid, kept)
	case cfg.Lock != "":
		return false, fmt.Errorf("container %d is locked now (%s): %s; try again once it is unlocked", vmid, cfg.Lock, kept)
	}
	if a.Path == shutdownLXCWait.Path {
		return g.Status != "running", nil
	}
	return false, nil
}

// inEffect says whether a request's effect is there.
func inEffect(g resource, cfg ctConfig, a protocol.Approved) bool {
	switch a.Path {
	case setLXCConfig.Path:
		return configHas(cfg, a.Params)
	case resizeLXC.Path:
		want, err := strconv.ParseInt(strings.TrimSuffix(first(a.Params["size"]), "G"), 10, 64)
		return err == nil && cfg.RootfsGiB >= want
	case startLXC.Path:
		return g.Status == "running"
	case shutdownLXC.Path, stopLXC.Path:
		return g.Status != "running"
	}
	return false // a restart leaves no trace to tell
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

// hasTags says whether a container has every tag of a tags parameter.
func hasTags(have []string, param []string) bool {
	for _, t := range splitTags(first(param)) {
		if !slices.Contains(have, t) {
			return false
		}
	}
	return true
}

// configHas says whether a configuration has every value a request sets.
func configHas(cfg ctConfig, params map[string][]string) bool {
	for k, v := range params {
		var ok bool
		switch k {
		case "digest":
			continue
		case "net0":
			ok = networkMatches(cfg.Net0, first(v))
		case "cores":
			ok = strconv.FormatInt(cfg.Cores, 10) == first(v)
		case "memory":
			ok = strconv.FormatInt(cfg.MemoryMiB, 10) == first(v)
		case "swap":
			ok = strconv.FormatInt(cfg.SwapMiB, 10) == first(v)
		case "onboot":
			ok = boolText(cfg.Onboot) == first(v)
		case "tags":
			ok = hasTags(cfg.Tags, v)
		}
		if !ok {
			return false
		}
	}
	return true
}

// Lookup implements kit.Looker: how much of a change is in effect, on the container that carries
// its marker (on any other, nothing is).
func (*lxcKind) Lookup(c *kit.Client, ch protocol.Change) (protocol.LookupStatus, bool, error) {
	if ch.Op == OpDeleteLXC {
		status, err := lookupDelete(c, ch)
		return status, true, err
	}
	g, cfg, found, err := container(c, ch)
	switch {
	case err != nil:
		return "", true, err
	case !found || !mine(ch, cfg):
		return protocol.LookupNotDone, true, nil
	}
	switch ch.Op {
	case OpAdoptLXC:
		for _, a := range ch.Requests {
			if !hasTags(cfg.Tags, a.Params["tags"]) {
				return protocol.LookupNotDone, true, nil
			}
		}
		return protocol.LookupDone, true, nil
	case OpRebootLXC:
		// A restart leaves no trace this change can be tied to: unknown, never done.
		return protocol.LookupUnknown, true, nil
	}
	n := 0
	for _, a := range ch.Requests {
		if inEffect(g, cfg, a) {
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

// lookupDelete tells how much of a delete-lxc is in effect: done when no guest has the VMID (or a
// VM has it now: a VMID is one guest's in the whole cluster); partly when the container that carries
// the marker was shut down and is still there; not done when it is there, or it was migrated. A
// container without the marker at the VMID is unknown: the one deleted and another made with its
// VMID since, or the one confirmed with its marker taken off; a person looks.
func lookupDelete(c *kit.Client, ch protocol.Change) (protocol.LookupStatus, error) {
	node, vmid, err := target(ch)
	if err != nil {
		return "", err
	}
	gs, err := guests(c)
	if err != nil {
		return "", err
	}
	g, ok := gs[vmid]
	if !ok || g.Type != "lxc" {
		return protocol.LookupDone, nil
	}
	cfg, err := containerConfig(c, g.Node, vmid)
	if err != nil {
		return "", err
	}
	switch {
	case !mine(ch, cfg):
		return protocol.LookupUnknown, nil
	case g.Node == node && g.Status != "running" && len(ch.Requests) > 1:
		return protocol.LookupPartly, nil // shut down, not deleted
	}
	return protocol.LookupNotDone, nil // there (or migrated: not deleted)
}
