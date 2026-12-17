package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"
)

const (
	vm  = "ProxmoxExistingVM"
	lxc = "ProxmoxLXC"
)

// A named guest is an existing VM or container, never a VM to create.
type guest struct {
	Kind, Name string
	Spec       struct {
		Node   string         `json:"node"`
		VMID   int            `json:"vmid"`
		Named  bool           `json:"named"`
		Bridge string         `json:"bridge"`
		IPv4   jsontext.Value `json:"ipv4"`
		Cores  int            `json:"cores"`
		Memory int            `json:"memoryMib"`
		Disk   int            `json:"diskGib"`
		Root   int            `json:"rootfsGib"`
		Swap   *int           `json:"swapMib"`
		Onboot *bool          `json:"onboot"`
		Power  string         `json:"power"`
	}
}

func guests(stack string, raw []byte) ([]guest, error) {
	var doc struct {
		Schema    string `json:"schema"`
		Resources []struct {
			Kind     string         `json:"kind"`
			Provider string         `json:"provider"`
			Name     string         `json:"name"`
			Spec     jsontext.Value `json:"spec"`
		} `json:"resources"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Schema != "mamela-graph/v2" {
		return nil, fmt.Errorf("%s: expected mamela-graph/v2", stack)
	}
	var result []guest
	for _, r := range doc.Resources {
		if r.Kind != vm && r.Kind != lxc {
			continue
		}
		g := guest{Kind: r.Kind, Name: r.Name}
		s := &g.Spec
		if r.Provider != "proxmox" || r.Name == "" || json.Unmarshal(r.Spec, s) != nil || !s.Named || s.VMID <= 0 || s.Node == "" {
			return nil, fmt.Errorf("%s/%s needs a named Proxmox guest with a positive VMID and placement", stack, r.Name)
		}
		if s.IPv4 != nil {
			var ref string
			if json.Unmarshal(s.IPv4, &ref) != nil || ref != "site:"+g.Name+".ipv4" {
				return nil, fmt.Errorf("%s must use its own site IPv4 binding", g.Name)
			}
		}
		result = append(result, g)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%s: no existing guests in the graph", stack)
	}
	return result, nil
}

type inventory struct {
	stacks map[string]bool
	ids    map[int]string
	nodes  map[string]string
}

func (inv *inventory) add(stack string, gs []guest) error {
	if inv.ids == nil {
		inv.stacks = make(map[string]bool)
		inv.ids = make(map[int]string)
		inv.nodes = make(map[string]string)
	}
	if inv.stacks[stack] {
		return fmt.Errorf("%s: duplicate stack identity. Check Pome names", stack)
	}
	inv.stacks[stack] = true
	for _, g := range gs {
		label := stack + "/" + g.Name
		if owner := inv.ids[g.Spec.VMID]; owner != "" {
			return fmt.Errorf("%s and %s share a VMID. Check ownership across stacks", label, owner)
		}
		if owner := inv.nodes[g.Name]; owner != "" {
			return fmt.Errorf("%s and %s share a node name. Check agent identity across stacks", label, owner)
		}
		inv.ids[g.Spec.VMID], inv.nodes[g.Name] = label, label
	}
	return nil
}

func identity(dir string) (string, error) {
	var m struct {
		Pome struct {
			Name string `toml:"name"`
		} `toml:"pome"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "Pome.toml"), &m); err != nil {
		return "", err
	}
	if m.Pome.Name == "" {
		return "", fmt.Errorf("%s: missing stack identity", dir)
	}
	return m.Pome.Name, nil
}

func checkList(dir string, gs []guest) error {
	var doc struct {
		Schema string `toml:"schema"`
		Rules  []struct {
			Provider, Kind string
			Names, Fields  []string
		} `toml:"require"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "mamela.require.toml"), &doc); err != nil {
		return err
	}
	if doc.Schema != "mamela-require/v1" {
		return errors.New("expected mamela-require/v1")
	}
	// A required ipv4 is site-bound. Its absence from the rule keeps the
	// address guest-managed. Never infer ownership from the guest name.
	expected := make(map[string]bool)
	for _, rule := range doc.Rules {
		if rule.Provider != "proxmox" || (rule.Kind != vm && rule.Kind != lxc) || len(rule.Names) == 0 {
			return errors.New("unexpected guest requirement")
		}
		for _, name := range rule.Names {
			id := rule.Kind + " " + name
			if _, ok := expected[id]; name == "" || ok {
				return errors.New("empty or duplicate guest requirement")
			}
			expected[id] = slices.Contains(rule.Fields, "ipv4")
		}
	}
	if len(expected) != len(gs) {
		return errors.New("guest list differs from mamela.require.toml")
	}
	for _, g := range gs {
		managed, ok := expected[g.Kind+" "+g.Name]
		if !ok {
			return fmt.Errorf("%s: unexpected guest or kind", g.Name)
		}
		if managed != (g.Spec.IPv4 != nil) {
			return fmt.Errorf("%s: IPv4 ownership differs from mamela.require.toml", g.Name)
		}
	}
	return nil
}
