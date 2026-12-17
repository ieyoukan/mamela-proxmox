package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const lxcState = `{"cores":2,"memoryMiB":512,"rootfsGiB":8,"running":true,"net0":"name=eth0,bridge=demo,ip=dhcp"}`

func observed(g guest, state string) record {
	r := record{Provider: "proxmox", Declared: true, Kind: g.Kind, Name: g.Name}
	o := &r.Observed
	o.ID, o.Kind, o.Name = g.Kind+" "+g.Name, g.Kind, g.Name
	o.IDs = map[string]string{"node": "host", "vmid": "9001"}
	o.Exists, o.Owned = true, true
	o.State = jsontext.Value(state)
	return r
}

func TestCompareLXC(t *testing.T) {
	g := example(t)
	r := observed(g, lxcState)
	b := binding{lxc, g.Name, "ipv4", "dhcp"}
	if diff, err := compare(g, r, []binding{b}); err != nil || len(diff) != 0 {
		t.Fatalf("zero swap and false onboot may be omitted: %v %v", diff, err)
	}
	for _, bindings := range [][]binding{nil, {b, b}, {{vm, g.Name, "ipv4", "dhcp"}}} {
		if _, err := compare(g, r, bindings); err == nil {
			t.Errorf("accepted missing or duplicate profile")
		}
	}
	g.Spec.Cores++
	*g.Spec.Onboot, *g.Spec.Swap = true, 128
	g.Spec.Bridge = "other"
	diff, err := compare(g, r, []binding{b})
	if err != nil || len(diff) != 4 {
		t.Fatalf("wanted four differences, got %v %v", diff, err)
	}
}

func TestCompareVM(t *testing.T) {
	g := example(t)
	g.Kind, g.Spec.Disk = vm, 16
	const state = `{"cores":2,"memoryMiB":512,"diskGiB":16,"running":true,
	"net0":"virtio=fake,bridge=demo","ipconfig0":"gw=192.0.2.1,ip=192.0.2.2/24"}`
	r := observed(g, state)
	b := []binding{{vm, g.Name, "ipv4", "192.0.2.2/24 via 192.0.2.1"}}
	if diff, err := compare(g, r, b); err != nil || len(diff) != 0 {
		t.Fatal(diff, err)
	}
	b[0].Value = "dhcp"
	diff, err := compare(g, r, b)
	if err != nil || len(diff) != 1 || diff[0] != "IPv4 differs" {
		t.Fatal("IPv4 drift must not print site values", diff, err)
	}
	g.Spec.IPv4 = nil
	g.Spec.Disk++
	if diff, err := compare(g, r, nil); err != nil || len(diff) != 1 || !strings.Contains(diff[0], "diskGib") {
		t.Fatal("guest-managed IPv4 with disk drift", diff, err)
	}
}

func TestRefuseUncertainObservation(t *testing.T) {
	g := example(t)
	b := []binding{{lxc, g.Name, "ipv4", "dhcp"}}
	for _, change := range []func(*record){
		func(r *record) { r.Observed.IDs["vmid"] = "9002" },
		func(r *record) { r.Observed.IDs["node"] = "other" },
		func(r *record) { r.Observed.Owned = false },
		func(r *record) { r.Observed.Adoptable = true },
		func(r *record) { r.Observed.Unfinished = true },
		func(r *record) { r.Declared = false },
		func(r *record) { r.Waiting = "other" },
		func(r *record) { r.Changes = []jsontext.Value{jsontext.Value("{}")} },
	} {
		r := observed(g, lxcState)
		change(&r)
		if _, err := compare(g, r, b); err == nil {
			t.Error("accepted uncertain record", r)
		}
	}
	for _, pair := range [][2]string{
		{`"cores":2`, `"cores":true`}, {"{", `{"pending":["cores"],`}, {"{", `{"missing":"net0",`},
		{"{", `{"swapMiB":null,`}, {"{", `{"onboot":null,`},
		{"bridge=demo", "bridge=demo,bridge=demo"}, {"ip=dhcp", "ip=dhcp,gw=192.0.2.1"},
		{"ip=dhcp", "ip=192.0.2.2/24"}, {"ip=dhcp", "ip=dhcp;extra"},
	} {
		r := observed(g, strings.Replace(lxcState, pair[0], pair[1], 1))
		if _, err := compare(g, r, b); err == nil {
			t.Error("accepted", pair[1])
		}
	}
}

func save(t *testing.T, db *sql.DB, stack string, hour int) {
	t.Helper()
	r := observed(example(t), lxcState)
	s := snapshot{Stack: stack, AsOf: time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC), Provided: map[string]record{r.Observed.ID: r}}
	raw, err := json.Marshal(s, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO snapshots VALUES (?, ?, 1)", fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), raw); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlyBaseline(t *testing.T) {
	t.Chdir(t.TempDir())
	path := "example #1.db"
	if _, err := latest(path, "stack"); err == nil {
		t.Fatal("accepted missing snapshot DB")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opened a new database")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE snapshots (digest TEXT, canonical BLOB, created_ms INTEGER)"); err != nil {
		t.Fatal(err)
	}
	save(t, db, "stack", 1)
	save(t, db, "stack", 2)
	save(t, db, "another", 3)
	ro, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.Exec("DELETE FROM snapshots"); err == nil {
		t.Fatal("snapshot DB is writable")
	}

	dir := filepath.Join("prod", "nginx")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "Pome.toml"), "[pome]\nname='stack'\n")
	const rules = `schema="mamela-require/v1"
[[require]]
provider="proxmox"
kind="ProxmoxLXC"
names=["example"]
fields=["ipv4"]
`
	const site = `[[declaration]]
stack="stack"
[[declaration.bind]]
kind="ProxmoxLXC"
name="example"
field="ipv4"
value="dhcp"
`
	require := filepath.Join(dir, "mamela.require.toml")
	write(require, rules)
	write("site.toml", site)
	var out bytes.Buffer
	check := func(raw string) error {
		out.Reset()
		return inspect(&out, &inventory{}, dir, []byte(raw), path, "site.toml")
	}
	if err := check(sample); err != nil || !strings.Contains(out.String(), "T02:00:00Z") {
		t.Fatalf("expected latest observation for this stack: %s %v", out.String(), err)
	}
	if err := check(strings.Replace(sample, `"cores":2`, `"cores":4`, 1)); err == nil || !strings.Contains(out.String(), "cores") {
		t.Fatal("missed CPU drift")
	}
	for _, names := range []string{`[]`, `["other"]`, `["example","example"]`, `["example","other"]`} {
		write(require, strings.Replace(rules, `["example"]`, names, 1))
		if err := check(sample); err == nil {
			t.Fatal("accepted", names)
		}
	}
	write(require, strings.Replace(rules, "fields=[\"ipv4\"]", "fields=[\"bridge\"]", 1))
	if err := check(sample); err == nil {
		t.Fatal("managed IP on a guest-managed interface")
	}
	if err := check(strings.Replace(sample, "\"ipv4\":\"site:example.ipv4\",", "", 1)); err != nil {
		t.Fatal(err)
	}
	write(require, rules)
	write("site.toml", site+site)
	if err := check(sample); err == nil {
		t.Fatal("duplicate site declaration")
	}
	write("site.toml", site)
	if _, err := db.Exec("UPDATE snapshots SET digest='broken' WHERE rowid=2"); err != nil {
		t.Fatal(err)
	}
	if err := check(sample); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatal("used older snapshot after corrupt row", err)
	}
}
