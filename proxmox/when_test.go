package proxmox

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ieyoukan/mamela/provider/protocol"
)

// What Mamela lists for a guest (`mamela check`, mamela.caps: ADR 0021 of Mamela) follows its
// declaration: a named guest's privileges are on its own /vms/<vmid>, a guest that manages nothing
// leads to configure (its tag) and the explicit operations only, and a named container is never
// deleted. An older Mamela, which reads none of it, lists everything at the pool.
func TestManifestSaysWhatADeclarationLeadsTo(t *testing.T) {
	m := New().Manifest()
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	evm, _ := m.KindOf(KindExistingVM)
	lxc, _ := m.KindOf(KindLXC)
	// reach lists, for a spec, each supported operation it leads to with its needs: "op: cap@ref".
	reach := func(k protocol.Kind, spec string) []string {
		var out []string
		for _, o := range k.Operations {
			if o.Support != protocol.Supported || !k.Reaches(o, []byte(spec)) {
				continue
			}
			var ns []string
			for _, n := range o.Needs {
				if k.Uses(n, []byte(spec)) {
					ns = append(ns, n.Capability+"@"+k.TargetRef(n.Target, []byte(spec)))
				}
			}
			out = append(out, string(o.Op)+": "+strings.Join(ns, " "))
		}
		return out
	}
	check := func(what string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}

	namedVM := `{"node":"pve3",` + evmSite + `,"vmid":160,"named":true}`
	check("a named VM that manages nothing", reach(evm, namedVM), []string{
		"configure-vm: VM.Config.Options@/vms/{vmid}",
		"reboot-vm: VM.PowerMgmt@/vms/{vmid}",
		"stop-vm: VM.PowerMgmt@/vms/{vmid}",
		"adopt-vm: VM.Config.Options@/vms/{vmid}",
	})
	check("a VM in the pool that manages everything", reach(evm, `{"node":"pve1",`+evmSite+`,"vmid":7004,"cores":4,"memoryMib":4096,"diskGib":40,"onboot":true,"power":"running"}`), []string{
		"configure-vm: VM.Config.CPU@/pool/{pool} VM.Config.Memory@/pool/{pool} VM.Config.Options@/pool/{pool}",
		"grow-vm-disk: VM.Config.Disk@/pool/{pool} Datastore.AllocateSpace@/storage/{diskStorage}",
		"start-vm: VM.PowerMgmt@/pool/{pool}",
		"reboot-vm: VM.PowerMgmt@/pool/{pool}",
		"stop-vm: VM.PowerMgmt@/pool/{pool}",
		"adopt-vm: VM.Config.Options@/pool/{pool}",
	})
	check("a named VM given a GPU", reach(evm, `{"node":"pve3",`+evmSite+`,"vmid":160,"named":true,"machine":"q35",`+
		`"hostpci":{"devices":[{"mapping":"gpu","pcie":true,"rombar":true,"xVga":false}]}}`), []string{
		"configure-vm: VM.Config.Options@/vms/{vmid} VM.Config.HWType@/vms/{vmid} Mapping.Use@/mapping/pci/{mapping}",
		"reboot-vm: VM.PowerMgmt@/vms/{vmid}",
		"stop-vm: VM.PowerMgmt@/vms/{vmid}",
		"adopt-vm: VM.Config.Options@/vms/{vmid}",
	})
	check("a named VM kept stopped, its memory managed", reach(evm, `{"node":"pve3",`+evmSite+`,"vmid":160,"named":true,"memoryMib":2048,"power":"stopped"}`), []string{
		"configure-vm: VM.Config.Memory@/vms/{vmid} VM.Config.Options@/vms/{vmid}",
		"shutdown-vm: VM.PowerMgmt@/vms/{vmid}",
		"reboot-vm: VM.PowerMgmt@/vms/{vmid}",
		"stop-vm: VM.PowerMgmt@/vms/{vmid}",
		"adopt-vm: VM.Config.Options@/vms/{vmid}",
	})
	check("a named container that manages its swap", reach(lxc, `{"node":"pve2",`+evmSite+`,"vmid":150,"named":true,"swapMib":512}`), []string{
		"configure-lxc: VM.Config.Memory@/vms/{vmid} VM.Config.Options@/vms/{vmid}",
		"reboot-lxc: VM.PowerMgmt@/vms/{vmid}",
		"stop-lxc: VM.PowerMgmt@/vms/{vmid}",
		"adopt-lxc: VM.Config.Options@/vms/{vmid}",
	})
	check("a container of the pool", reach(lxc, `{`+lxcSite+`,"vmid":7005,"rootfsGib":8,"power":"running"}`), []string{
		"configure-lxc: VM.Config.Options@/pool/{pool}",
		"grow-lxc-rootfs: VM.Config.Disk@/pool/{pool} Datastore.AllocateSpace@/storage/{diskStorage}",
		"start-lxc: VM.PowerMgmt@/pool/{pool}",
		"reboot-lxc: VM.PowerMgmt@/pool/{pool}",
		"stop-lxc: VM.PowerMgmt@/pool/{pool}",
		"adopt-lxc: VM.Config.Options@/pool/{pool}",
		"delete-lxc: VM.PowerMgmt@/pool/{pool} VM.Allocate@/pool/{pool}",
	})

	// An older Mamela asks for the manifest without ADR 0021's members: every operation, at the pool.
	old := m.WithoutWhen()
	oevm, _ := old.KindOf(KindExistingVM)
	if got := reach(oevm, namedVM); len(got) != 7 || !strings.Contains(strings.Join(got, " "), "start-vm: VM.PowerMgmt@/pool/{pool}") {
		t.Errorf("without when: %v", got)
	}
	// The needs are what they were: the bootstrap's grants and the guard's check read them.
	for i, k := range m.Kinds {
		for j, o := range k.Operations {
			for n, need := range o.Needs {
				if was := old.Kinds[i].Operations[j].Needs[n]; was.Capability != need.Capability || was.Target.Ref != need.Target.Ref {
					t.Errorf("%s %s: need %d is %+v, without when %+v", k.Kind, o.Op, n, need, was)
				}
			}
		}
	}
}

// Every change the diff makes for a guest is of an operation the manifest says its declaration
// leads to, and its requests need only the privileges the manifest says it uses: what Mamela lists
// is what the provider does (the host refuses a diff that strays, and the guard's grants follow the
// needs).
func TestDiffStaysWithinWhatTheManifestSays(t *testing.T) {
	m := New().Manifest()
	type guest struct {
		kind   protocol.ResourceKind
		fields []string // the values it may manage
		run    func(r protocol.Resource, o protocol.Observed, running, tagged, preview bool) []protocol.Change
		site   string
	}
	guests := []guest{
		{KindExistingVM, []string{`"cores":4`, `"memoryMib":4096`, `"diskGib":40`, `"onboot":true`, `"machine":"q35"`,
			`"hostpci":{"devices":[{"mapping":"gpu","pcie":true,"rombar":true,"xVga":false}]}`},
			func(r protocol.Resource, o protocol.Observed, running, tagged, preview bool) []protocol.Change {
				s, err := existingVMSpec(r.Spec)
				if err != nil {
					t.Fatalf("%s: %v", r.Spec, err)
				}
				// It has a device the declaration does not have (hostpci1): a declared list removes it.
				st := ExistingVMState{Cores: 2, MemoryMiB: 2048, DiskGiB: 20, DiskStorage: "local-lvm", Running: running, Tagged: tagged, Tags: []string{"k3s"},
					Hostpci: map[string]string{"hostpci1": "mapping=old"}}
				if !s.Named {
					st.Pool = "lab"
				}
				return existingVMChanges(r, s, o, st, preview)
			}, evmSite},
		{KindLXC, []string{`"cores":4`, `"memoryMib":4096`, `"swapMib":512`, `"rootfsGib":40`, `"onboot":true`},
			func(r protocol.Resource, o protocol.Observed, running, tagged, preview bool) []protocol.Change {
				s, err := lxcSpec(r.Spec)
				if err != nil {
					t.Fatalf("%s: %v", r.Spec, err)
				}
				st := LXCState{Cores: 2, MemoryMiB: 2048, SwapMiB: 0, RootfsGiB: 8, RootfsStorage: "local-lvm", Running: running, Tagged: tagged, Tags: []string{"web"}}
				if !s.Named {
					st.Pool = "lab"
				}
				return lxcChanges(r, s, o, st, preview)
			}, `"pool":"lab","tag":"mamela-lab","vmidMin":7000,"vmidMax":7009`},
	}
	cases, changes := 0, map[protocol.Op]int{}
	for _, g := range guests {
		k, _ := m.KindOf(g.kind)
		for mask := range 1 << len(g.fields) {
			for _, power := range []string{"", `"power":"running"`, `"power":"stopped"`} {
				for _, named := range []bool{false, true} {
					node, vmid := "pve1", "7004"
					parts := []string{`"node":"` + node + `"`, g.site}
					if named {
						node, vmid = "pve3", "160"
						parts = []string{`"node":"` + node + `"`, g.site, `"named":true`}
					}
					parts = append(parts, `"vmid":`+vmid)
					for i, f := range g.fields {
						if mask&(1<<i) != 0 {
							parts = append(parts, f)
						}
					}
					if power != "" {
						parts = append(parts, power)
					}
					r := declare(g.kind, "g", "{"+strings.Join(parts, ",")+"}")
					o := protocol.Observed{ID: r.ID, Kind: g.kind, Name: "g", Exists: true, Owned: true, Version: "v",
						IDs: map[string]string{"node": node, "vmid": vmid}}
					for _, running := range []bool{false, true} {
						for _, tagged := range []bool{false, true} {
							for _, preview := range []bool{false, true} {
								cases++
								for _, c := range g.run(r, o, running, tagged, preview) {
									changes[c.Op]++
									within(t, k, r, c)
								}
							}
						}
					}
				}
			}
		}
	}
	// Every operation a diff makes is tried (deleting a container is only explicit).
	for _, op := range []protocol.Op{OpConfigureVM, OpGrow, OpStart, OpShutdown, OpConfigureLXC, OpGrowLXC, OpStartLXC, OpShutdownLXC} {
		if changes[op] == 0 {
			t.Errorf("no case makes %s", op)
		}
	}
	if cases < 500 {
		t.Fatalf("only %d cases", cases)
	}
}

// within checks one change against what the manifest says r's declaration leads to and uses.
func within(t *testing.T, k protocol.Kind, r protocol.Resource, c protocol.Change) {
	t.Helper()
	i := slices.IndexFunc(k.Operations, func(o protocol.Operation) bool { return o.Op == c.Op })
	if i < 0 {
		t.Fatalf("%s: %s is not in the manifest", r.Spec, c.Op)
	}
	o := k.Operations[i]
	if o.Support != protocol.Supported {
		return // shown and denied: never carried out
	}
	if !k.Reaches(o, r.Spec) {
		t.Errorf("%s: the diff returns %s, which the manifest says the declaration does not lead to", r.Spec, c.Op)
		return
	}
	for _, a := range c.Requests {
		privs, ok := PrivilegesOf(protocol.Call{Method: a.Method, Path: a.Path, Form: slices.Sorted(maps.Keys(a.Params))})
		if !ok {
			t.Fatalf("%s %s: the catalog does not know %s %s %v", r.Spec, c.Op, a.Method, a.Path, a.Params)
		}
		for _, p := range privs {
			if !slices.ContainsFunc(o.Needs, func(n protocol.Need) bool {
				return n.Target.Ref == p.Ref && slices.Contains(p.Privs, n.Capability) && k.Uses(n, r.Spec)
			}) {
				t.Errorf("%s: %s sends %s %s (%s), which needs %v at %s: the manifest does not say the declaration uses it",
					r.Spec, c.Op, a.Method, a.Path, fmt.Sprint(slices.Sorted(maps.Keys(a.Params))), p.Privs, p.Ref)
			}
		}
	}
}
