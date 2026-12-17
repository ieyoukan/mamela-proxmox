// Command mamela-proxmox-review checks named guest declarations for one
// cluster. It never opens provider credentials, plans, or sends a request.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

const usage = "usage: mamela-proxmox-review [--same-as REV] [--db FILE --site FILE] DIR..."

func inspect(out io.Writer, inv *inventory, dir string, raw []byte, db, site string) error {
	stack, err := identity(dir)
	if err != nil {
		return err
	}
	gs, err := guests(stack, raw)
	if err != nil {
		return err
	}
	if err := inv.add(stack, gs); err != nil {
		return err
	}
	if err := checkList(dir, gs); err != nil {
		return err
	}
	if db != "" {
		return baseline(out, stack, gs, db, site)
	}
	return nil
}

func mamela(out io.Writer, args ...string) error {
	cmd := exec.Command("mamela", args...)
	cmd.Env = append(os.Environ(), "EMELA_POMEPROXY=off")
	cmd.Stdout, cmd.Stderr = out, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mamela %s: %w", args[0], err)
	}
	return nil
}

func run(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("mamela-proxmox-review", flag.ContinueOnError)
	db := fs.String("db", "", "saved Mamela SQLite database (read only)")
	site := fs.String("site", "", "operator site file for the saved observation")
	base := fs.String("same-as", "", "compare stack, graph and capabilities at a git revision")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 || (*db == "") != (*site == "") {
		return errors.New(usage)
	}
	empty := false
	fs.Visit(func(f *flag.Flag) { empty = empty || f.Value.String() == "" })
	if empty {
		return errors.New(usage)
	}
	var inv inventory
	for _, path := range fs.Args() {
		dir, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, path)
		if err := mamela(out, "pin", "--check", dir); err != nil {
			return err
		}
		// Also require a controller new enough to enforce declaration rules.
		if err := mamela(io.Discard, "check", "--review", dir); err != nil {
			return err
		}
		if *base != "" {
			if err := mamela(out, "check", "--same-as", *base, dir); err != nil {
				return err
			}
		}
		var graph bytes.Buffer
		if err := mamela(&graph, "eval", "--json", "--twice", dir); err != nil {
			return err
		}
		if err := inspect(out, &inv, dir, graph.Bytes(), *db, *site); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	fmt.Fprintf(out, "%d existing guests with distinct VMIDs, node names and expected IPv4 ownership.\n", len(inv.ids))
	return nil
}

func main() {
	if err := run(os.Stdout, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "mamela-proxmox-review:", err)
		os.Exit(1)
	}
}
