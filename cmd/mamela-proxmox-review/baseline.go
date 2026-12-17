package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
)

type binding struct {
	Kind, Name, Field, Value string
}

func siteBindings(path, stack string) ([]binding, error) {
	var site struct {
		Declarations []struct {
			Stack    string    `toml:"stack"`
			Bindings []binding `toml:"bind"`
		} `toml:"declaration"`
	}
	if _, err := toml.DecodeFile(path, &site); err != nil {
		// Parser errors can contain values from the operator's site file.
		return nil, errors.New("cannot read site TOML")
	}
	var matches int
	var result []binding
	for _, d := range site.Declarations {
		if d.Stack == stack {
			result = d.Bindings
			matches++
		}
	}
	if matches != 1 {
		return nil, errors.New("expected one site declaration for this stack")
	}
	return result, nil
}

// Snapshot state uses provider field names, distinct from Graph spec names.
// False booleans and zero swap may be absent in a saved observation.
type observedState struct {
	Cores   int      `json:"cores"`
	Memory  int      `json:"memoryMiB"`
	Disk    int      `json:"diskGiB"`
	Root    int      `json:"rootfsGiB"`
	Swap    int      `json:"swapMiB"`
	Onboot  bool     `json:"onboot"`
	Running bool     `json:"running"`
	Net     string   `json:"net0"`
	IP      string   `json:"ipconfig0"`
	Pending []string `json:"pending"`
	Missing string   `json:"missing"`
}

func options(raw string) (map[string]string, error) {
	values := make(map[string]string)
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" || v == "" || values[k] != "" || strings.Contains(v, "=") ||
			strings.Contains(part, ";") || strings.IndexFunc(part, unicode.IsSpace) >= 0 {
			return nil, errors.New("ambiguous interface options")
		}
		values[k] = v
	}
	return values, nil
}

func ipv4(addr map[string]string) (string, error) {
	if addr["ip"] == "dhcp" && addr["gw"] == "" {
		return "dhcp", nil
	}
	ip, err := netip.ParsePrefix(addr["ip"])
	gw, gwErr := netip.ParseAddr(addr["gw"])
	if err != nil || gwErr != nil || !ip.Addr().Is4() || !gw.Is4() {
		return "", errors.New("expected DHCP or static IPv4 with gateway")
	}
	return addr["ip"] + " via " + addr["gw"], nil
}

func compare(g guest, r record, bindings []binding) ([]string, error) {
	s, obj := g.Spec, r.Observed
	if r.Provider != "proxmox" || !r.Declared || r.Waiting != "" || !obj.Exists || !obj.Owned || obj.Adoptable || obj.Unfinished ||
		r.Kind != g.Kind || r.Name != g.Name || obj.Kind != g.Kind || obj.Name != g.Name ||
		obj.ID != g.Kind+" "+g.Name || obj.IDs["node"] != s.Node || obj.IDs["vmid"] != strconv.Itoa(s.VMID) || len(r.Changes) != 0 {
		return nil, errors.New("unresolved identity, ownership or changes")
	}
	// JSON null must not silently turn into the default for an omitted
	// provider field (e.g. false onboot or zero swap).
	var fields map[string]jsontext.Value
	if json.Unmarshal(obj.State, &fields) != nil || len(fields) == 0 {
		return nil, errors.New("missing or malformed guest state")
	}
	for _, value := range fields {
		if value.Kind() == 'n' {
			return nil, errors.New("unexpected null in guest state")
		}
	}
	var seen observedState
	if json.Unmarshal(obj.State, &seen) != nil || len(seen.Pending) != 0 || seen.Missing != "" {
		return nil, errors.New("invalid, pending or missing observation")
	}
	if s.Onboot == nil || s.Bridge == "" || s.Cores <= 0 || s.Memory <= 0 ||
		(s.Power != "running" && s.Power != "stopped") || (g.Kind == vm && s.Disk <= 0) ||
		(g.Kind == lxc && (s.Root <= 0 || s.Swap == nil || *s.Swap < 0)) {
		return nil, errors.New("incomplete guest declaration")
	}
	var diff []string
	field := func(name string, have, want any) {
		if have != want {
			diff = append(diff, fmt.Sprintf("%s: observed %v, declared %v", name, have, want))
		}
	}
	field("cores", seen.Cores, s.Cores)
	field("memoryMib", seen.Memory, s.Memory)
	field("onboot", seen.Onboot, *s.Onboot)
	power := "stopped"
	if seen.Running {
		power = "running"
	}
	field("power", power, s.Power)
	if g.Kind == vm {
		field("diskGib", seen.Disk, s.Disk)
	} else {
		field("swapMib", seen.Swap, *s.Swap)
		field("rootfsGib", seen.Root, s.Root)
	}

	nic, err := options(seen.Net)
	if err != nil || nic["bridge"] == "" {
		return nil, errors.New("missing or ambiguous net0 bridge")
	}
	if nic["bridge"] != s.Bridge {
		diff = append(diff, "bridge differs")
	}
	if s.IPv4 == nil {
		return diff, nil
	}
	var matches []string
	for _, b := range bindings {
		if b.Kind == g.Kind && b.Name == g.Name && b.Field == "ipv4" {
			matches = append(matches, b.Value)
		}
	}
	if len(matches) != 1 || matches[0] == "" {
		return nil, errors.New("expected one IPv4 binding")
	}
	if g.Kind == vm {
		nic, err = options(seen.IP)
		if err != nil {
			return nil, err
		}
	}
	address, err := ipv4(nic)
	if err != nil {
		return nil, err
	}
	if address != matches[0] {
		diff = append(diff, "IPv4 differs")
	}
	return diff, nil
}

func baseline(out io.Writer, name string, gs []guest, db, site string) error {
	bindings, err := siteBindings(site, name)
	if err != nil {
		return err
	}
	saved, err := latest(db, name)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Saved observation:", saved.AsOf.Format(time.RFC3339Nano))
	mismatch := false
	for _, g := range gs {
		diff, err := compare(g, saved.Provided[g.Kind+" "+g.Name], bindings)
		if err != nil {
			return fmt.Errorf("%s: %w", g.Name, err)
		}
		for _, d := range diff {
			mismatch = true
			fmt.Fprintln(out, g.Name, d)
		}
	}
	if mismatch {
		return errors.New("guest fields differ from the snapshot. Review a fresh plan")
	}
	fmt.Fprintln(out, "Guest fields match that snapshot. Check its age and a fresh plan before promotion.")
	return nil
}
