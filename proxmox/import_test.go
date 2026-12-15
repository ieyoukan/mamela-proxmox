package proxmox_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ieyoukan/mamela-proxmox/fakepve"
	"github.com/ieyoukan/mamela-proxmox/proxmox"
	"github.com/ieyoukan/mamela/provider/protocol"
	"github.com/ieyoukan/mamela/provider/providertest"
)

// importObjects is what `mamela import terraform` gives the provider: the managed resources of a
// state (in its modules too), named as Mamela names them (modules, name and index, joined by -).
func importObjects(t *testing.T, state []byte) []protocol.ImportObject {
	t.Helper()
	type resource struct {
		Address string         `json:"address"`
		Mode    string         `json:"mode"`
		Type    string         `json:"type"`
		Name    string         `json:"name"`
		Index   jsontext.Value `json:"index"`
		Values  jsontext.Value `json:"values"`
	}
	type module struct {
		Resources    []resource `json:"resources"`
		ChildModules []module   `json:"child_modules"`
	}
	var s struct {
		Values struct {
			Root module `json:"root_module"`
		} `json:"values"`
	}
	if err := json.Unmarshal(state, &s); err != nil {
		t.Fatal(err)
	}
	var out []protocol.ImportObject
	modules := regexp.MustCompile(`module\.([^.\[]+)(?:\["?([^\]"]*)"?\])?`)
	var walk func(m module)
	walk = func(m module) {
		for _, r := range m.Resources {
			if r.Mode != "managed" {
				continue
			}
			var parts []string
			for _, x := range modules.FindAllStringSubmatch(strings.TrimSuffix(r.Address, "."+r.Type+"."+r.Name), -1) {
				parts = append(parts, x[1])
				if x[2] != "" {
					parts = append(parts, x[2])
				}
			}
			parts = append(parts, r.Name)
			if len(r.Index) > 0 {
				parts = append(parts, strings.Trim(string(r.Index), `"`))
			}
			out = append(out, protocol.ImportObject{Address: r.Address, Type: r.Type, Name: strings.Join(parts, "-"), Values: r.Values})
		}
		for _, c := range m.ChildModules {
			walk(c)
		}
	}
	walk(s.Values.Root)
	return out
}

func canonical(b []byte) string {
	var v any
	json.Unmarshal(b, &v)
	out, _ := json.Marshal(v, json.Deterministic(true))
	return string(out)
}

func importAll(t *testing.T, state []byte, settings []byte) (map[string]protocol.Imported, map[string]string) {
	t.Helper()
	res, err := proxmox.New().Import(context.Background(), protocol.ImportParams{Objects: importObjects(t, state), Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	got, skipped := map[string]protocol.Imported{}, map[string]string{}
	for _, r := range res.Resources {
		got[r.Address] = r
	}
	for _, s := range res.Skipped {
		skipped[s.Address] = s.Why
	}
	return got, skipped
}

// VMs Terraform made move to Mamela: each one inside the guard's boundary is declared as it is
// (without an image: Mamela did not make it), with the IDs observing finds it by; a template, a
// VM outside the boundary and a container are not imported, with why. After adopt-vm, each is
// Mamela's: a VM whose Terraform apply was not made is grown and resized to what the state
// says, one declared stopped (started = false) is shut down, and the others are in sync. A lost or
// unsent adopt is recovered.
func TestImportFromTerraform(t *testing.T) {
	tf := fakepve.New().AddTerraformVMs()
	got, skipped := importAll(t, tf.State, guardSettings)
	for addr, want := range map[string]string{
		"proxmox_virtual_environment_vm.web": `{` + site + `,"cpu":2,"memoryMiB":2048,"diskGiB":20,` +
			`"network":{"mode":"static","address":"192.0.2.50/24","gateway":"192.0.2.1","dns":["192.0.2.1"]}}`,
		"proxmox_vm_qemu.db": `{` + site + `,"cpu":1,"memoryMiB":1024,"diskGiB":10,"network":{"mode":"dhcp"},"stopped":true}`,
		"proxmox_vm_qemu.drifted": `{` + site + `,"cpu":2,"memoryMiB":2048,"diskGiB":16,` +
			`"network":{"mode":"static","address":"192.0.2.70/24","gateway":"192.0.2.1","dns":["192.0.2.1"]}}`,
		"proxmox_virtual_environment_vm.batch": `{` + site + `,"cpu":1,"memoryMiB":1024,"diskGiB":8,"network":{"mode":"dhcp"},"stopped":true}`,
	} {
		r, ok := got[addr]
		if !ok {
			t.Errorf("%s is not imported: %s", addr, skipped[addr])
			continue
		}
		if canonical(r.Spec) != canonical([]byte(want)) || r.Kind != proxmox.Kind {
			t.Errorf("%s: %s %s, want %s", addr, r.Kind, r.Spec, want)
		}
	}
	if ids := got["proxmox_vm_qemu.db"].IDs; !maps.Equal(ids, map[string]string{"node": "pve1", "vmid": "7006"}) {
		t.Errorf("db's IDs: %v", ids)
	}
	for addr, why := range map[string]string{
		"proxmox_virtual_environment_vm.legacy":       "VMID 120 is outside Mamela's VMIDs 7000..7009",
		"proxmox_virtual_environment_vm.template":     "it is a template",
		"proxmox_virtual_environment_container.dns":   "no kind of provider proxmox imports",
		"data.proxmox_virtual_environment_nodes.all":  "",
		"proxmox_virtual_environment_vm.not-in-state": "",
	} {
		if !strings.Contains(skipped[addr], why) || (why == "") != (skipped[addr] == "") {
			t.Errorf("%s: skipped %q, want %q", addr, skipped[addr], why)
		}
	}
	if len(got) != 4 || len(skipped) != 3 {
		t.Errorf("imported %d, skipped %v", len(got), skipped)
	}
	// Without the guard's boundary there is nothing to import into.
	_, none := importAll(t, tf.State, nil)
	if !strings.Contains(none["proxmox_vm_qemu.db"], "[provider.proxmox.guard]") {
		t.Errorf("without settings: %v", none)
	}

	var desired []protocol.Resource
	var adopting []protocol.Adopting
	var adopt []providertest.Explicit
	for _, addr := range []string{"proxmox_virtual_environment_vm.web", "proxmox_vm_qemu.db", "proxmox_vm_qemu.drifted", "proxmox_virtual_environment_vm.batch"} {
		r := got[addr]
		id := string(r.Kind) + " " + r.Name
		desired = append(desired, protocol.Resource{ID: id, Kind: r.Kind, Name: r.Name, Spec: r.Spec})
		adopting = append(adopting, protocol.Adopting{Resource: id, IDs: r.IDs})
		adopt = append(adopt, providertest.Explicit{Op: proxmox.OpAdopt, Resource: id})
	}
	providertest.Run(t, providertest.Suite{
		Provider:      providertest.BuildWASI(t, "../cmd/proxmox-provider"),
		Catalog:       providertest.Catalog(t, "../pome/catalogs/proxmox.json"),
		NewAPI:        func() http.Handler { return newFake() },
		GuardSettings: guardSettings,
		ScriptCredentials: protocol.ScriptCredentials{TokenID: "mamela@pve!lab", TokenFile: "/token",
			GuardTokenID: "mamela-audit@pve!audit", GuardTokenFile: "/audit-token"},
		Cases: []providertest.Case{{Name: "terraform-vms", Desired: desired, Adopting: adopting, Explicit: adopt,
			World: func(api http.Handler) { api.(*fakepve.Server).AddTerraformVMs() }}},
	})
}

// Realistic states of both Terraform providers: each VM is imported or skipped with why, and
// nothing outside the boundary is ever declared.
func TestImportRealisticStates(t *testing.T) {
	for _, file := range []string{"testdata/terraform-bpg.json", "testdata/terraform-telmate.json"} {
		state, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		got, skipped := importAll(t, state, guardSettings)
		var want struct {
			Imported map[string]string `json:"imported"` // address -> spec
			Skipped  map[string]string `json:"skipped"`  // address -> a part of why
		}
		expect, err := os.ReadFile(strings.TrimSuffix(file, ".json") + ".want.json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(expect, &want); err != nil {
			t.Fatal(err)
		}
		for addr, spec := range want.Imported {
			if r, ok := got[addr]; !ok || canonical(r.Spec) != canonical([]byte(spec)) {
				t.Errorf("%s: %s: %s (skipped: %s), want %s", file, addr, r.Spec, skipped[addr], spec)
			}
		}
		for addr, why := range want.Skipped {
			if !strings.Contains(skipped[addr], why) {
				t.Errorf("%s: %s: skipped %q, want %q", file, addr, skipped[addr], why)
			}
		}
		if len(got) != len(want.Imported) || len(skipped) != len(want.Skipped) {
			t.Errorf("%s: imported %v, skipped %v", file, slices.Sorted(maps.Keys(got)), skipped)
		}
	}
}

// The whole move, as a person makes it: `mamela import terraform` with the state's JSON writes the
// declarations (with the Pome's generated Proxmox.Kinds), says what it does not import and why,
// and the declaration that uses them evaluates into a graph of the VMs.
func TestImportTerraformCommand(t *testing.T) {
	if os.Getenv("MAMELA_TOOLCHAIN_DIR") == "" {
		t.Skip("MAMELA_TOOLCHAIN_DIR: the toolchain of Mamela")
	}
	tf := fakepve.New().AddTerraformVMs()
	dir := t.TempDir()
	decl := filepath.Join(dir, "decl")
	writeDeclaration(t, decl, `import Mamela

fn main() {
  Mamela.run(|_nodes, _providers| { () })
}
`)
	files := map[string]string{
		"state.json": string(tf.State),
		"mamela.providers.toml": `[provider.proxmox]
api_url = "https://pve.example:8006/api2/json"
auth = "proxmox"
token_id = "mamela@pve!lab"
token_file = "token"
catalog = "pome:proxmox"

[provider.proxmox.guard]
node = "pve1"
pool = "lab"
vmid_min = 7000
vmid_max = 7009
tag = "mamela-lab"
disk_storage = "local-lvm"
image_storage = "local"
bridge = "vmbr0"
operating_token = "mamela@pve!lab"
max_vms = 4
min_host_mem_available_mib = 4096
max_storage_used_percent = 80
`,
		"token": "secret",
	}
	for name, data := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mamela := func(args ...string) string { t.Helper(); return runMamela(t, args...) }
	out := mamela("import", "terraform", "--state", filepath.Join(dir, "state.json"), "--db", filepath.Join(dir, "state.db"), "--by", "tester",
		"--providers", filepath.Join(dir, "mamela.providers.toml"), decl)
	for _, want := range []string{
		"4 of 7 resources import, as 4 declarations",
		"proxmox_virtual_environment_vm.legacy", "VMID 120 is outside Mamela's VMIDs 7000..7009",
		"proxmox_virtual_environment_vm.template", "it is a template",
		`mamela act --confirm web adopt-vm "ProxmoxVM web"`,
		"terraform state rm 'proxmox_virtual_environment_vm.batch'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("import: no %q in\n%s", want, out)
		}
	}
	src, _ := os.ReadFile(filepath.Join(decl, "src/imported.emel"))
	for _, want := range []string{"import Proxmox.Kinds.{", "pub fn imported(providers: use Mamela.AnyProvider) -> Imported {",
		"Kinds.provider(providers, |proxmox_kinds| {", "proxmox_vm_db = proxmox_kinds.proxmox_vm(", "stopped: Some(True)"} {
		if !strings.Contains(string(src), want) {
			t.Errorf("imported.emel: no %q in\n%s", want, src)
		}
	}
	// The imported VMs are declared with the provider's typed declarations, bound to no site: main
	// gives them its root providers, with which the Pome's generated kinds open their own provider.
	os.WriteFile(filepath.Join(decl, "src/main.emel"), []byte(`import Mamela
import Imported

fn main() {
  Mamela.run(|_nodes, providers| {
    Imported.imported(providers)
  })
}
`), 0o644)
	graph := mamela("eval", decl)
	for _, want := range []string{"4 resources", `"diskGiB":16`, `"stopped":true`, `"address":"192.0.2.50/24"`} {
		if !strings.Contains(graph, want) {
			t.Errorf("the graph has no %s:\n%s", want, graph)
		}
	}
}

// writeDeclaration writes a declaration's Pome in dir: one that uses this repository's Pome and
// Mamela's (a checkout of github.com/ieyoukan/mamela next to this one), with main.emel as its
// program.
func writeDeclaration(t *testing.T, dir, main string) {
	t.Helper()
	repo, _ := filepath.Abs("..")
	lock, _ := os.ReadFile("../examples/homelab/Pome.lock")
	for name, data := range map[string]string{
		"Pome.toml": `[pome]
name = "example.com/decl"
version = "0.1.0"
emela = "0.29.0"

[build]
target = "wasm"

[dependencies]
"github.com/ieyoukan/mamela/pome/mamela" = "v0.5.0"
"github.com/ieyoukan/mamela-proxmox/pome" = "v0.4.1"

[replace]
"github.com/ieyoukan/mamela/pome/mamela" = { path = "` + filepath.Join(repo, "../mamela/pome/mamela") + `" }
"github.com/ieyoukan/mamela-proxmox/pome" = { path = "` + filepath.Join(repo, "pome") + `" }
`,
		"Pome.lock":     string(lock),
		"src/main.emel": main,
	} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runMamela runs the mamela command of the Mamela this module requires.
func runMamela(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"tool", "-modfile=../tools.mod", "mamela"}, args...)...)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mamela %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// A declaration of containers with the Pome's site evaluates into their specs: lxc, the site's
// boundary, the VMID, and only the values given; named_lxc, a named container on its own node, here
// through site_on with the provider main opened itself (the form for a Pome the operator does not
// trust); and the generated Proxmox.Kinds writes the same. Each gives back the container as a node.
func TestLXCDeclarationEvaluates(t *testing.T) {
	if os.Getenv("MAMELA_TOOLCHAIN_DIR") == "" {
		t.Skip("MAMELA_TOOLCHAIN_DIR: the toolchain of Mamela")
	}
	decl := filepath.Join(t.TempDir(), "decl")
	writeDeclaration(t, decl, `import Mamela
import Proxmox.{Lxc, Site, Stopped}
import Proxmox.Kinds.{ProxmoxLxc, Running}

fn site() -> Site {
  Site(
    node: "pve1",
    pool: "mamela",
    disk_storage: "local-lvm",
    image_storage: "local",
    bridge: "vmbr0",
    tag: "mamela",
    vmid_min: 7000,
    vmid_max: 7099,
  )
}

fn main() {
  Mamela.run(|nodes, providers| {
    Proxmox.site(providers, site(), |px| {
      dns = containers(px)
      with m = nodes.Machine(dns) {
        m.package("nginx")
      }
    })
    with p = providers.Provider("proxmox") {
      Proxmox.site_on(p, site(), |px| {
        px.named_lxc("pve2", Lxc(cores: Some(2), ..Proxmox.lxc_of("far", 150)))
      })
    }
    Kinds.provider(providers, |kinds| {
      kinds.proxmox_lxc(
        ProxmoxLxc(
          bridge: None,
          ipv4: None,
          name: "typed",
          node: "pve1",
          pool: "mamela",
          tag: "mamela",
          vmid_min: 7000,
          vmid_max: 7099,
          vmid: 7008,
          named: None,
          cores: Some(2),
          memory_mib: None,
          swap_mib: Some(0),
          rootfs_gib: None,
          onboot: None,
          power: Some(Running),
        ),
      )
      kinds.proxmox_lxc(
        ProxmoxLxc(
          bridge: None,
          ipv4: None,
          name: "typed-far",
          node: "pve3",
          pool: "mamela",
          tag: "mamela",
          vmid_min: 7000,
          vmid_max: 7099,
          vmid: 160,
          named: Some(True),
          cores: None,
          memory_mib: None,
          swap_mib: None,
          rootfs_gib: None,
          onboot: None,
          power: None,
        ),
      )
    })
  })
}

fn containers(px: use Proxmox.Lxcs) -> Mamela.Node {
  dns = px.lxc(Lxc(memory_mib: Some(1024), rootfs_gib: Some(8), onboot: Some(True), ..Proxmox.lxc_of("dns", 7005)))
  px.lxc(Lxc(power: Some(Stopped), ..Proxmox.lxc_of("batch", 7006)))
  px.lxc(Proxmox.lxc_of("bare", 7007))
  dns
}
`)
	graph := runMamela(t, "eval", "-json", decl)
	var g struct {
		Resources []struct {
			Kind     string         `json:"kind"`
			Name     string         `json:"name"`
			Provider string         `json:"provider"`
			Spec     jsontext.Value `json:"spec"`
		} `json:"resources"`
	}
	start := strings.Index(graph, "{")
	if start < 0 || json.Unmarshal([]byte(graph[start:]), &g) != nil {
		t.Fatalf("not a graph:\n%s", graph)
	}
	const site = `"node":"pve1","pool":"mamela","tag":"mamela","vmidMin":7000,"vmidMax":7099`
	want := map[string]string{
		"dns":       `{` + site + `,"vmid":7005,"memoryMib":1024,"rootfsGib":8,"onboot":true}`,
		"batch":     `{` + site + `,"vmid":7006,"power":"stopped"}`,
		"bare":      `{` + site + `,"vmid":7007}`,
		"typed":     `{` + site + `,"vmid":7008,"cores":2,"swapMib":0,"power":"running"}`,
		"far":       `{` + strings.Replace(site, `"pve1"`, `"pve2"`, 1) + `,"vmid":150,"cores":2,"named":true}`,
		"typed-far": `{` + strings.Replace(site, `"pve1"`, `"pve3"`, 1) + `,"vmid":160,"named":true}`,
	}
	n := 0
	for _, r := range g.Resources {
		if r.Kind != "ProxmoxLXC" {
			continue
		}
		n++
		if r.Provider != "proxmox" || canonical(r.Spec) != canonical([]byte(want[r.Name])) {
			t.Errorf("%s: %s %s, want %s", r.Name, r.Provider, r.Spec, want[r.Name])
		}
	}
	if n != len(want) || !strings.Contains(graph, `"dns/nginx"`) {
		t.Errorf("the graph:\n%s", graph)
	}
}

// A declaration of named VMs evaluates into their specs: named_vm, on its own node, with the site's
// boundary, the VMID, named, and only the values given; and the generated Proxmox.Kinds writes the
// same. Each gives back the VM as a node.
func TestNamedVMDeclarationEvaluates(t *testing.T) {
	if os.Getenv("MAMELA_TOOLCHAIN_DIR") == "" {
		t.Skip("MAMELA_TOOLCHAIN_DIR: the toolchain of Mamela")
	}
	decl := filepath.Join(t.TempDir(), "decl")
	writeDeclaration(t, decl, `import Mamela
import Proxmox.{ExistingVm, Site, Stopped}
import Proxmox.Kinds.{ProxmoxExistingVm}

fn site() -> Site {
  Site(
    node: "pve1",
    pool: "mamela",
    disk_storage: "local-lvm",
    image_storage: "local",
    bridge: "vmbr0",
    tag: "mamela",
    vmid_min: 7000,
    vmid_max: 7099,
  )
}

fn main() {
  Mamela.run(|nodes, providers| {
    Proxmox.site(providers, site(), |px| {
      k3s = vms(px)
      with m = nodes.Machine(k3s) {
        m.package("nginx")
      }
    })
    Kinds.provider(providers, |kinds| {
      kinds.proxmox_existing_vm(
        ProxmoxExistingVm(
          bridge: None,
          ipv4: None,
          name: "typed",
          node: "pve2",
          pool: "mamela",
          tag: "mamela",
          vmid_min: 7000,
          vmid_max: 7099,
          vmid: 170,
          named: Some(True),
          cores: None,
          memory_mib: None,
          disk_gib: None,
          onboot: None,
          machine: None,
          hostpci: None,
          power: Some("running"),
        ),
      )
    })
  })
}

fn vms(px: use Proxmox.NamedVms) -> Mamela.Node {
  k3s = px.named_vm("pve3", ExistingVm(cores: Some(4), memory_mib: Some(8192), disk_gib: Some(40), onboot: Some(True), ..Proxmox.existing_vm_of("k3s-a", 160)))
  px.named_vm("pve3", ExistingVm(power: Some(Stopped), ..Proxmox.existing_vm_of("batch", 161)))
  px.named_vm("pve2", Proxmox.existing_vm_of("bare", 162))
  k3s
}
`)
	graph := runMamela(t, "eval", "-json", decl)
	var g struct {
		Resources []struct {
			Kind     string         `json:"kind"`
			Name     string         `json:"name"`
			Provider string         `json:"provider"`
			Spec     jsontext.Value `json:"spec"`
		} `json:"resources"`
	}
	start := strings.Index(graph, "{")
	if start < 0 || json.Unmarshal([]byte(graph[start:]), &g) != nil {
		t.Fatalf("not a graph:\n%s", graph)
	}
	site := func(node string) string {
		return `"node":"` + node + `","pool":"mamela","tag":"mamela","vmidMin":7000,"vmidMax":7099,"named":true`
	}
	want := map[string]string{
		"k3s-a": `{` + site("pve3") + `,"vmid":160,"cores":4,"memoryMib":8192,"diskGib":40,"onboot":true}`,
		"batch": `{` + site("pve3") + `,"vmid":161,"power":"stopped"}`,
		"bare":  `{` + site("pve2") + `,"vmid":162}`,
		"typed": `{` + site("pve2") + `,"vmid":170,"power":"running"}`,
	}
	n := 0
	for _, r := range g.Resources {
		if r.Kind != "ProxmoxExistingVM" {
			continue
		}
		n++
		if r.Provider != "proxmox" || canonical(r.Spec) != canonical([]byte(want[r.Name])) {
			t.Errorf("%s: %s %s, want %s", r.Name, r.Provider, r.Spec, want[r.Name])
		}
	}
	if n != len(want) || !strings.Contains(graph, `"k3s-a/nginx"`) {
		t.Errorf("the graph:\n%s", graph)
	}
}

// What a declaration gives the Pome is all it can declare with, and the compiler refuses the rest:
// a recipe given the site's VMs cannot declare a container (with site or site_on), the handler that
// holds the site cannot be opened outside the Pome, no function can take the site's effects by name
// without being given them, and they cannot leave the site that opened them.
func TestSiteCapabilitiesRefuse(t *testing.T) {
	dir := os.Getenv("MAMELA_TOOLCHAIN_DIR")
	if dir == "" {
		t.Skip("MAMELA_TOOLCHAIN_DIR: the toolchain of Mamela")
	}
	const head = `import Mamela
import Proxmox.{Site}

fn site() -> Site {
  Site(
    node: "pve1",
    pool: "mamela",
    disk_storage: "local-lvm",
    image_storage: "local",
    bridge: "vmbr0",
    tag: "mamela",
    vmid_min: 7000,
    vmid_max: 7099,
  )
}
`
	for name, c := range map[string]struct{ main, want string }{
		"a recipe of VMs declares a named container": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    Proxmox.site(providers, site(), |px| { only_vms(px) })
  })
}

fn only_vms(px: use Proxmox.Vms) {
  px.named_lxc("pve2", Proxmox.lxc_of("far", 150))
}
`, "E4401"},
		"a recipe of containers declares a VM, untrusted": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    with p = providers.Provider("proxmox") {
      Proxmox.site_on(p, site(), |px| { only_containers(px) })
    }
  })
}

fn only_containers(px: use Proxmox.Lxcs) {
  px.vm(Proxmox.Vm(name: "web", cpu: 1, memory_mib: 1024, disk_gib: 10, image: "ubuntu-24.04", network: Mamela.Dhcp))
}
`, "E4401"},
		"a recipe of named containers declares a named VM": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    Proxmox.site(providers, site(), |px| { only_named_containers(px) })
  })
}

fn only_named_containers(px: use Proxmox.NamedLxcs) {
  px.named_vm("pve3", Proxmox.existing_vm_of("k3s-a", 160))
}
`, "E4401"},
		"a named VM taken by name": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    Proxmox.site(providers, site(), |_px| { anywhere() })
  })
}

fn anywhere() {
  px <- Proxmox.NamedVms
  px.named_vm("pve3", Proxmox.existing_vm_of("k3s-a", 160))
}
`, "E4301"},
		"the site's handler opened outside the Pome": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    with p = providers.Provider("proxmox") {
      with px = Proxmox.OnSite(p, site()) {
        px.lxc(Proxmox.lxc_of("dns", 7005))
      }
    }
  })
}
`, "E2104"},
		"an effect taken by name": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    Proxmox.site(providers, site(), |_px| { anywhere() })
  })
}

fn anywhere() {
  px <- Proxmox.NamedLxcs
  px.named_lxc("pve2", Proxmox.lxc_of("far", 150))
}
`, "E4301"},
		"the site's effects leave it": {`
fn main() {
  Mamela.run(|_nodes, providers| {
    later = Proxmox.site(providers, site(), |px| { || px.lxc(Proxmox.lxc_of("dns", 7005)) })
    later()
  })
}
`, "E4405"},
	} {
		decl := filepath.Join(t.TempDir(), "decl")
		writeDeclaration(t, decl, head+c.main)
		cmd := exec.Command(filepath.Join(dir, "emela"), "check")
		cmd.Dir = decl
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "error["+c.want+"]") {
			t.Errorf("%s: emela check: %v, want %s\n%s", name, err, c.want, out)
		}
	}
}
