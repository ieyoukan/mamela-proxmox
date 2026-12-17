package main

import (
	"io"
	"strings"
	"testing"
)

const sample = `{"schema":"mamela-graph/v2","resources":[
  {"provider":"proxmox","kind":"ProxmoxLXC","name":"example","spec":{
    "node":"host","vmid":9001,"named":true,"bridge":"demo","ipv4":"site:example.ipv4",
    "cores":2,"memoryMib":512,"rootfsGib":8,"swapMib":0,"onboot":false,"power":"running"}}]}`

func example(t *testing.T) guest {
	t.Helper()
	gs, err := guests("stack-a", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	return gs[0]
}

func TestClusterIdentity(t *testing.T) {
	g := example(t)
	var inv inventory
	if err := inv.add("stack-a", []guest{g}); err != nil {
		t.Fatal(err)
	}
	if err := inv.add("stack-a", nil); err == nil {
		t.Fatal("accepted the same stack name twice")
	}
	other := g
	other.Kind, other.Name = vm, "another"
	if err := inv.add("stack-b", []guest{other}); err == nil {
		t.Fatal("shared VMID across kinds")
	}
	g.Spec.VMID++
	if err := inv.add("stack-c", []guest{g}); err == nil {
		t.Fatal("shared node name with different VMIDs")
	}
}

func TestGuestContract(t *testing.T) {
	for _, sub := range [][2]string{
		{"site:example.ipv4", "site:other.ipv4"}, {"true", "false"}, {"9001", "0"},
		{"9001", "true"}, {"proxmox", "other"}, {"mamela-graph/v2", "mamela-graph/v3"},
	} {
		if _, err := guests("stack-a", []byte(strings.Replace(sample, sub[0], sub[1], 1))); err == nil {
			t.Errorf("accepted replacement of %s with %s", sub[0], sub[1])
		}
	}

	for _, ip := range []string{"null", "\"\""} {
		if _, err := guests("stack-a", []byte(strings.Replace(sample, "\"site:example.ipv4\"", ip, 1))); err == nil {
			t.Fatal("accepted empty site profile")
		}
	}
}

func TestRefusePartialReview(t *testing.T) {
	for _, args := range [][]string{nil, {"--db", "x", "dir"}, {"--site", "s", "dir"}, {"--same-as", "", "dir"}, {"--db", "", "--site", "", "dir"}} {
		if err := run(io.Discard, args); err == nil || err.Error() != usage {
			t.Fatalf("%v: %v", args, err)
		}
	}
}
