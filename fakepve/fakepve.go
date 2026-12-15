// Package fakepve is a fake of the Proxmox VE API calls the provider uses, for its tests: VMs,
// containers and storage contents in memory, tasks that end at once, and configuration digests
// that refuse a change based on an older read (HTTP 500, as Proxmox does).
package fakepve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// VM is one fake guest: a VM, or a container (Type lxc).
type VM struct {
	VMID        int64
	Name, Node  string
	Pool        string
	Description string
	Cores       int64
	Memory      int64
	DiskGiB     int64
	Tags        string
	Running     bool
	Type        string            // qemu (when empty) or lxc
	Uptime      int64             // seconds, while running (120 when 0)
	Config      map[string]string // other parameters, as created
	Serial      int               // bumped on every change; the digest is derived from it
	Template    bool              // converted to a template
	Base        int64             // the template it is a linked clone of
	IDE2        string            // the seed's drive
	// A VM someone else made (Terraform) may have more than one socket, its disk on another
	// storage (local-lvm when empty) and its network device written out (net0).
	Sockets         int64
	DiskStorage     string
	Net0, IPConfig0 string
	// A container's swap (MiB) and whether it starts at boot; its root filesystem is DiskGiB on
	// DiskStorage (local-lvm when empty), its cores none (all of the node's) when 0.
	Swap   int64
	Onboot bool
	// Protection and Lock (a backup's, ...) are what a container is refused deleting with.
	// Stubborn is a container that does not shut down: a shutdown's task ends with an error (it was
	// not forced), and it keeps running.
	Protection bool
	Lock       string
	Stubborn   bool
	// Drives are a VM's other drives, as its configuration shows them (scsi1: a volume proxmox-csi
	// attached, ide2: its cloud-init drive): no request the fake takes changes them, and a request
	// that names a drive (or deletes anything but a PCI device) is refused.
	Drives map[string]string
	// Machine and HostPCI (hostpciN by its number) are a VM's machine type and PCI devices as it
	// runs with them; Pending what changes of them Proxmox applies when it next starts (key ->
	// value, "" for a removal): a running VM's changes of them wait there, and a start or a restart
	// applies them. Its configuration shows them applied (as Proxmox's GET config does).
	Machine string
	HostPCI map[int]string
	Pending map[string]string
	// MemUsed is the memory a running VM uses now (MiB), as the cluster's resources say (none when
	// 0).
	MemUsed int64
}

// hardware are a VM's machine type and PCI devices with what is pending applied.
func (v *VM) hardware() (machine string, pci map[string]string) {
	machine, pci = v.Machine, map[string]string{}
	for i, d := range v.HostPCI {
		pci["hostpci"+strconv.Itoa(i)] = d
	}
	for k, x := range v.Pending {
		switch {
		case k == "machine":
			machine = x
		case x == "":
			delete(pci, k)
		default:
			pci[k] = x
		}
	}
	return machine, pci
}

// applyPending applies what is pending (at a start or a restart).
func (v *VM) applyPending() {
	if len(v.Pending) == 0 {
		return
	}
	machine, pci := v.hardware()
	v.Machine, v.HostPCI, v.Pending = machine, map[int]string{}, nil
	for k, d := range pci {
		i, _ := strconv.Atoi(strings.TrimPrefix(k, "hostpci"))
		v.HostPCI[i] = d
	}
	v.Serial++
}

func (v VM) digest() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d/%d", v.VMID, v.Serial)))
	return hex.EncodeToString(sum[:20])
}

// Server is the fake API.
type Server struct {
	mu      sync.Mutex
	vms     map[int64]*VM
	volumes map[string]string // volid -> content
	failed  map[string]string // the tasks that ended with an error: UPID -> exit status
	// Uploads counts the uploads it received.
	Uploads int
	// Node is the node of the fake cluster ("pve1"), with every other node a guest is on (all
	// online); Permissions are what /access/permissions answers for any token; MemAvailable (bytes)
	// and DiskTotal, DiskUsed (bytes, of every storage) what the nodes' and storages' status say,
	// unless NodeMemAvailable has the node; ImportStorages the storages that accept images.
	Node                              string
	Permissions                       map[string]map[string]int
	MemAvailable, DiskTotal, DiskUsed int64
	NodeMemAvailable                  map[string]int64
	ImportStorages                    []string
	// Mappings are the cluster's PCI resource mappings (id -> its map: "node=pve1,path=0000:01:00,id=10de:1c03"),
	// and PCI each node's PCI devices (as GET /nodes/{node}/hardware/pci lists them).
	Mappings map[string][]string
	PCI      map[string][]PCIDevice
	// Sent are the requests that change something it received, in order ("PUT /nodes/pve1/qemu/7000/config
	// cores,digest": the method, the path and the names of the form's parameters).
	Sent []string
}

// PCIDevice is a PCI device of a node: its address ("0000:01:00.0"), class ("0x030000"), vendor and
// device IDs ("0x10de", "0x1c03") and IOMMU group (-1 when the node's IOMMU is off).
type PCIDevice struct {
	ID         string `json:"id"`
	Class      string `json:"class"`
	Vendor     string `json:"vendor"`
	Device     string `json:"device"`
	IOMMUGroup int    `json:"iommugroup"`
}

// nodes are the cluster's nodes: Node and every node a guest is on, sorted.
func (s *Server) nodes() []string {
	out := []string{s.Node}
	for _, v := range s.vms {
		if !slices.Contains(out, v.Node) {
			out = append(out, v.Node)
		}
	}
	slices.Sort(out)
	return out
}

// New returns a fake with no VMs and empty storages, on node pve1 with 64 GiB of memory available
// and storages of 1 TiB, a tenth used, of which "local" accepts images to import.
func New() *Server {
	return &Server{vms: map[int64]*VM{}, volumes: map[string]string{}, failed: map[string]string{}, Node: "pve1",
		MemAvailable: 64 << 30, DiskTotal: 1 << 40, DiskUsed: 100 << 30, ImportStorages: []string{"local"}}
}

// Put stores a VM as is.
func (s *Server) Put(v VM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vms[v.VMID] = &v
}

// VMs returns a copy of the VMs.
func (s *Server) VMs() map[int64]VM {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int64]VM{}
	for k, v := range s.vms {
		out[k] = *v
	}
	return out
}

// Volumes returns the volumes on the storages.
func (s *Server) Volumes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.volumes))
}

func reply(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.MarshalWrite(w, map[string]any{"data": data}, json.Deterministic(true))
}

// diskOption writes the size as Proxmox does: in MiB after an import (3.5 GiB), in GiB once resized.
func diskOption(v *VM) string {
	if v.DiskStorage != "" && v.DiskStorage != "local-lvm" {
		return fmt.Sprintf("%s:vm-%d-disk-0,size=%dG", v.DiskStorage, v.VMID, v.DiskGiB)
	}
	switch {
	case v.Template:
		return fmt.Sprintf("local-lvm:base-%d-disk-0,discard=on,size=3584M", v.VMID)
	case v.Base != 0 && v.DiskGiB == 3:
		return fmt.Sprintf("local-lvm:base-%d-disk-0/vm-%d-disk-0,discard=on,size=3584M", v.Base, v.VMID)
	case v.Base != 0:
		return fmt.Sprintf("local-lvm:base-%d-disk-0/vm-%d-disk-0,discard=on,size=%dG", v.Base, v.VMID, v.DiskGiB)
	}
	if v.DiskGiB == 3 {
		return fmt.Sprintf("local-lvm:vm-%d-disk-0,discard=on,size=3584M", v.VMID)
	}
	return fmt.Sprintf("local-lvm:vm-%d-disk-0,discard=on,size=%dG", v.VMID, v.DiskGiB)
}

// changedFunc reads a change's form and refuses it when its digest is not the configuration's.
type changedFunc func(w http.ResponseWriter, r *http.Request, v *VM) bool

func upid(node, kind string, vmid int64) string {
	return fmt.Sprintf("UPID:%s:0000AAAA:0000BBBB:00000000:%s:%d:fake@pve!t:", node, kind, vmid)
}

// SentTo are the requests that change something it received for one guest (its path's VMID).
func (s *Server) SentTo(vmid int64) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, x := range s.Sent {
		if strings.Contains(x, fmt.Sprintf("/%d/", vmid)) || strings.Contains(x, fmt.Sprintf("/%d ", vmid)) {
			out = append(out, x)
		}
	}
	return out
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method != "GET" {
		r.ParseForm() // the form of a PUT or POST (an upload's multipart body is left for its handler)
		s.Sent = append(s.Sent, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+strings.Join(slices.Sorted(maps.Keys(r.PostForm)), ",")))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /cluster/resources", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.vms)) {
			v := s.vms[id]
			status, uptime, typ := "stopped", int64(0), "qemu"
			if v.Running {
				status, uptime = "running", 120
				if v.Uptime != 0 {
					uptime = v.Uptime
				}
			}
			if v.Type != "" {
				typ = v.Type
			}
			r := map[string]any{"vmid": v.VMID, "name": v.Name, "node": v.Node, "pool": v.Pool, "type": typ,
				"status": status, "uptime": uptime}
			if v.Running && v.MemUsed > 0 {
				r["mem"] = v.MemUsed << 20
			}
			if v.Template {
				r["template"] = 1
			}
			if v.Tags != "" {
				r["tags"] = v.Tags
			}
			out = append(out, r)
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("GET /cluster/status", func(w http.ResponseWriter, r *http.Request) {
		nodes := s.nodes()
		out := []map[string]any{{"type": "cluster", "name": "fake", "quorate": 1, "nodes": len(nodes)}}
		for _, n := range nodes {
			out = append(out, map[string]any{"type": "node", "name": n, "online": 1})
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("GET /nodes/{node}/status", func(w http.ResponseWriter, r *http.Request) {
		mem, ok := s.NodeMemAvailable[r.PathValue("node")]
		if !ok {
			mem = s.MemAvailable
		}
		reply(w, 200, map[string]any{"memory": map[string]any{"available": mem, "free": mem, "total": 128 << 30}})
	})
	mux.HandleFunc("GET /nodes/{node}/storage/{storage}/status", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"total": s.DiskTotal, "used": s.DiskUsed})
	})
	mux.HandleFunc("GET /nodes/{node}/storage", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		for _, st := range s.ImportStorages {
			out = append(out, map[string]any{"storage": st})
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("GET /access/permissions", func(w http.ResponseWriter, r *http.Request) {
		perms := s.Permissions
		if perms == nil {
			perms = map[string]map[string]int{}
		}
		reply(w, 200, perms)
	})
	vm := func(w http.ResponseWriter, r *http.Request) *VM {
		id, _ := strconv.ParseInt(r.PathValue("vmid"), 10, 64)
		v, ok := s.vms[id]
		if !ok || v.Node != r.PathValue("node") || v.Type == "lxc" {
			reply(w, 500, nil)
			return nil
		}
		return v
	}
	mux.HandleFunc("GET /nodes/{node}/qemu/{vmid}/config", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			cfg := map[string]any{"name": v.Name, "cores": v.Cores, "memory": strconv.FormatInt(v.Memory, 10),
				"description": v.Description, "digest": v.digest(), "scsi0": diskOption(v)}
			if v.Tags != "" {
				cfg["tags"] = v.Tags
			}
			if v.Template {
				cfg["template"] = 1
			}
			if v.IDE2 != "" {
				cfg["ide2"] = v.IDE2
			}
			if v.Sockets != 0 {
				cfg["sockets"] = v.Sockets
			}
			if v.Onboot {
				cfg["onboot"] = 1
			}
			for k, d := range v.Drives {
				cfg[k] = d
			}
			machine, pci := v.hardware()
			if machine != "" {
				cfg["machine"] = machine
			}
			for k, d := range pci {
				cfg[k] = d
			}
			if v.IPConfig0 != "" {
				cfg["ipconfig0"] = v.IPConfig0
			}
			switch {
			case v.Net0 != "":
				cfg["net0"] = v.Net0
			case v.Config["net0"] != "":
				cfg["net0"] = v.Config["net0"]
			}
			reply(w, 200, cfg)
		}
	})
	mux.HandleFunc("GET /nodes/{node}/qemu/{vmid}/pending", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			out := []map[string]any{{"key": "cores", "value": v.Cores}, {"key": "memory", "value": strconv.FormatInt(v.Memory, 10)}}
			current := map[string]string{}
			if v.Machine != "" {
				current["machine"] = v.Machine
			}
			for i, d := range v.HostPCI {
				current["hostpci"+strconv.Itoa(i)] = d
			}
			keys := slices.Collect(maps.Keys(current))
			for k := range v.Pending {
				if !slices.Contains(keys, k) {
					keys = append(keys, k)
				}
			}
			slices.Sort(keys)
			for _, k := range keys {
				e := map[string]any{"key": k}
				if x, ok := current[k]; ok {
					e["value"] = x
				}
				switch x, ok := v.Pending[k]; {
				case ok && x == "":
					e["delete"] = 1
				case ok:
					e["pending"] = x
				}
				out = append(out, e)
			}
			reply(w, 200, out)
		}
	})
	mux.HandleFunc("GET /cluster/mapping/pci", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.Mappings)) {
			out = append(out, map[string]any{"id": id, "map": s.Mappings[id]})
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("GET /nodes/{node}/hardware/pci", func(w http.ResponseWriter, r *http.Request) {
		out := s.PCI[r.PathValue("node")]
		if out == nil {
			out = []PCIDevice{}
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("GET /nodes/{node}/storage/{storage}/content", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		prefix := r.PathValue("storage") + ":" + r.URL.Query().Get("content") + "/"
		for _, id := range slices.Sorted(maps.Keys(s.volumes)) {
			if strings.HasPrefix(id, prefix) {
				out = append(out, map[string]any{"volid": id})
			}
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("POST /nodes/{node}/storage/{storage}/upload", func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			reply(w, 400, "not multipart")
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		form := map[string]string{}
		var name, content string
		var order []string
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			order = append(order, p.FormName())
			if p.FormName() == "filename" {
				name, content = p.FileName(), string(b)
			} else {
				form[p.FormName()] = string(b)
			}
		}
		// pveproxy reads these fields in this order, then the file; anything else is a bad request.
		if strings.Join(order, ",") != "content,checksum-algorithm,checksum,filename" {
			reply(w, 400, "fields out of order: "+strings.Join(order, ","))
			return
		}
		sum := sha256.Sum256([]byte(content))
		if name == "" || form["checksum-algorithm"] != "sha256" || (form["checksum"] != hex.EncodeToString(sum[:]) && !strings.HasPrefix(content, "fake ")) {
			reply(w, 400, "checksum mismatch or no file")
			return
		}
		s.volumes[r.PathValue("storage")+":"+form["content"]+"/"+name] = content
		s.Uploads++
		reply(w, 200, upid(r.PathValue("node"), "imgcopy", 0))
	})
	mux.HandleFunc("POST /nodes/{node}/qemu", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		id, _ := strconv.ParseInt(r.PostForm.Get("vmid"), 10, 64)
		if _, exists := s.vms[id]; exists || id == 0 {
			reply(w, 500, "VM already exists")
			return
		}
		// The disk is imported from an uploaded image, the seed attached from an uploaded ISO.
		_, from, _ := strings.Cut(r.PostForm.Get("scsi0"), "import-from=")
		from, _, _ = strings.Cut(from, ",")
		seed, _, _ := strings.Cut(r.PostForm.Get("ide2"), ",")
		if _, ok := s.volumes[from]; !ok {
			reply(w, 500, "no image "+from)
			return
		}
		if _, ok := s.volumes[seed]; !ok && seed != "" {
			reply(w, 500, "no seed "+seed)
			return
		}
		cores, _ := strconv.ParseInt(r.PostForm.Get("cores"), 10, 64)
		mem, _ := strconv.ParseInt(r.PostForm.Get("memory"), 10, 64)
		cfg := map[string]string{}
		for k := range r.PostForm {
			cfg[k] = r.PostForm.Get(k)
		}
		s.vms[id] = &VM{VMID: id, Name: r.PostForm.Get("name"), Node: r.PathValue("node"), Pool: r.PostForm.Get("pool"),
			Description: r.PostForm.Get("description"), Cores: cores, Memory: mem, DiskGiB: 3, Config: cfg, IDE2: r.PostForm.Get("ide2")}
		reply(w, 200, upid(r.PathValue("node"), "qmcreate", id))
	})
	// A template: a stopped VM converted once; a linked clone: a new VM on its base disk.
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/template", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			if v.Running {
				reply(w, 500, "you can't convert a running VM to a template")
				return
			}
			v.Template = true
			v.Serial++
			reply(w, 200, nil)
		}
	})
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/clone", func(w http.ResponseWriter, r *http.Request) {
		src := vm(w, r)
		if src == nil {
			return
		}
		r.ParseForm()
		id, _ := strconv.ParseInt(r.PostForm.Get("newid"), 10, 64)
		switch {
		case !src.Template || r.PostForm.Get("full") != "0":
			reply(w, 500, "linked clone feature is only available for templates")
			return
		case id == 0:
			reply(w, 400, "newid is required")
			return
		}
		if _, exists := s.vms[id]; exists {
			reply(w, 500, "VM already exists")
			return
		}
		s.vms[id] = &VM{VMID: id, Name: r.PostForm.Get("name"), Node: src.Node, Pool: r.PostForm.Get("pool"),
			Description: r.PostForm.Get("description"), Cores: src.Cores, Memory: src.Memory, DiskGiB: 3, Base: src.VMID,
			Config: map[string]string{"net0": src.Config["net0"]}}
		reply(w, 200, upid(src.Node, "qmclone", src.VMID))
	})
	var changed changedFunc = func(w http.ResponseWriter, r *http.Request, v *VM) bool {
		r.ParseForm()
		if d := r.PostForm.Get("digest"); d != "" && d != v.digest() {
			reply(w, 500, "detected modified configuration")
			return false
		}
		return true
	}
	mux.HandleFunc("PUT /nodes/{node}/qemu/{vmid}/resize", func(w http.ResponseWriter, r *http.Request) {
		v := vm(w, r)
		if v == nil || !changed(w, r, v) {
			return
		}
		n, _ := strconv.ParseInt(strings.TrimSuffix(r.PostForm.Get("size"), "G"), 10, 64)
		if r.PostForm.Get("disk") != "scsi0" || n < v.DiskGiB {
			reply(w, 500, "shrinking disks is not supported")
			return
		}
		v.DiskGiB = n
		v.Serial++
		reply(w, 200, upid(v.Node, "resize", v.VMID))
	})
	mux.HandleFunc("PUT /nodes/{node}/qemu/{vmid}/config", func(w http.ResponseWriter, r *http.Request) {
		v := vm(w, r)
		if v == nil || !changed(w, r, v) {
			return
		}
		for k := range r.PostForm {
			switch {
			case slices.Contains([]string{"digest", "cores", "memory", "tags", "description", "ide2", "onboot", "machine", "delete", "net0", "ipconfig0"}, k):
			case isHostPCI(k):
				// Proxmox lets only root pass a device by its address (check_hostpci_perm).
				if !strings.HasPrefix(r.PostForm.Get(k), "mapping=") {
					reply(w, 403, "only root can set '"+k+"' config for non-mapped devices")
					return
				}
			default:
				reply(w, 400, "the fake takes no parameter "+k+" (a drive)")
				return
			}
		}
		var del []string
		if d := r.PostForm.Get("delete"); d != "" {
			del = strings.Split(d, ",")
			for _, k := range del {
				if !isHostPCI(k) {
					reply(w, 400, "the fake deletes only PCI devices, not "+k)
					return
				}
			}
		}
		if _, ok := v.Drives["ide2"]; ok && r.PostForm.Get("ide2") != "" {
			reply(w, 500, "ide2 is taken (its cloud-init drive)")
			return
		}
		if net0 := r.PostForm.Get("net0"); net0 != "" {
			v.Net0 = net0
		}
		if ip := r.PostForm.Get("ipconfig0"); ip != "" {
			v.IPConfig0 = ip
		}
		if o := r.PostForm.Get("onboot"); o != "" {
			v.Onboot = o == "1"
		}
		if c := r.PostForm.Get("cores"); c != "" {
			v.Cores, _ = strconv.ParseInt(c, 10, 64)
		}
		if m := r.PostForm.Get("memory"); m != "" {
			v.Memory, _ = strconv.ParseInt(m, 10, 64)
		}
		if t := r.PostForm.Get("tags"); t != "" {
			v.Tags = t
		}
		if d, ok := r.PostForm["description"]; ok {
			v.Description = d[0]
		}
		if d := r.PostForm.Get("ide2"); d != "" {
			seed, _, _ := strings.Cut(d, ",")
			if _, ok := s.volumes[seed]; !ok {
				reply(w, 500, "no seed "+seed)
				return
			}
			v.IDE2 = d
		}
		// The machine type and PCI devices wait for the next start while the VM runs.
		hw := map[string]string{}
		for k := range r.PostForm {
			if k == "machine" || isHostPCI(k) {
				hw[k] = r.PostForm.Get(k)
			}
		}
		for _, k := range del {
			hw[k] = ""
		}
		if len(hw) > 0 {
			if v.Pending == nil {
				v.Pending = map[string]string{}
			}
			maps.Copy(v.Pending, hw)
			if !v.Running {
				v.applyPending()
			}
		}
		v.Serial++
		reply(w, 200, nil)
	})
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/status/start", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			if v.Template {
				reply(w, 500, "you can't start a vm if it's a template")
				return
			}
			v.Running = true
			v.applyPending()
			reply(w, 200, upid(v.Node, "qmstart", v.VMID))
		}
	})
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/status/reboot", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			v.applyPending() // a restart starts it again
			reply(w, 200, upid(v.Node, "qmreboot", v.VMID))
		}
	})
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/status/reset", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			if !v.Running {
				reply(w, 500, "VM is not running")
				return
			}
			reply(w, 200, upid(v.Node, "qmreset", v.VMID))
		}
	})
	// A shutdown asks the guest to power off: the fake's guests always do.
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/status/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			if !v.Running {
				reply(w, 500, "VM is not running")
				return
			}
			v.Running = false
			reply(w, 200, upid(v.Node, "qmshutdown", v.VMID))
		}
	})
	mux.HandleFunc("POST /nodes/{node}/qemu/{vmid}/status/stop", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			v.Running = false
			reply(w, 200, upid(v.Node, "qmstop", v.VMID))
		}
	})
	// Proxmox refuses to delete a running VM; it reads a DELETE's parameters from the query.
	mux.HandleFunc("DELETE /nodes/{node}/qemu/{vmid}", func(w http.ResponseWriter, r *http.Request) {
		if v := vm(w, r); v != nil {
			if v.Running {
				reply(w, 500, "VM is running")
				return
			}
			if r.URL.Query().Get("destroy-unreferenced-disks") != "1" || r.ContentLength > 0 {
				reply(w, 400, "destroy-unreferenced-disks=1 is expected in the query")
				return
			}
			for _, other := range s.vms {
				if other.Base == v.VMID {
					reply(w, 500, fmt.Sprintf("base volume of template %d is used by linked clone %d", v.VMID, other.VMID))
					return
				}
			}
			delete(s.vms, v.VMID)
			reply(w, 200, upid(v.Node, "qmdestroy", v.VMID))
		}
	})
	s.containers(mux, changed)
	mux.HandleFunc("GET /nodes/{node}/tasks/{upid}/status", func(w http.ResponseWriter, r *http.Request) {
		exit, failed := s.failed[r.PathValue("upid")]
		if !failed {
			exit = "OK"
		}
		reply(w, 200, map[string]string{"status": "stopped", "exitstatus": exit})
	})
	mux.ServeHTTP(w, r)
}

// isHostPCI says whether a key is a PCI device's (hostpci0..hostpci15).
func isHostPCI(k string) bool {
	n, ok := strings.CutPrefix(k, "hostpci")
	i, err := strconv.Atoi(n)
	return ok && err == nil && strconv.Itoa(i) == n && i < 16
}
