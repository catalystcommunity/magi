package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// admin runs the commands "admin <command>".
func (c *cli) admin(args []string) error {
	if len(args) == 0 || args[0] != "hosts" {
		return errors.New("admin hosts [-json]")
	}
	fs := flag.NewFlagSet("admin hosts", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	res, err := c.magi.AdminInferenceHosts(c.ctx, magiapi.AdminInferenceHostsRequest{})
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(res.Hosts)
	}
	if res.Release != nil {
		fmt.Printf("Inference host release: %s\n", *res.Release)
	}
	if len(res.Hosts) == 0 {
		fmt.Println("No inference host connected to this Magi since it started.")
		return nil
	}
	return printHosts(os.Stdout, res.Hosts)
}

// printHosts prints one table: for each host a line of the host, then a
// line for each GPU, engine, and model file.
func printHosts(out io.Writer, hosts []magiapi.AdminInferenceHost) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "HOST\tPART\tNAME\tFACTS")
	for _, h := range hosts {
		conn := "not connected"
		if h.Connected {
			conn = "connected"
		}
		facts := []string{conn, "report " + time.UnixMilli(int64(h.AtMs)).Format("15:04:05")}
		if h.Error != nil {
			facts = append(facts, "error: "+*h.Error)
		}
		st := h.Status
		if st != nil {
			state := st.State
			if st.Reason != nil {
				state += " (" + *st.Reason + ")"
			}
			facts = append(facts, state, fmt.Sprintf("%d in flight", st.InFlight))
			// A host program from before the updates reports no version.
			if st.Version != nil {
				facts = append(facts, "version "+*st.Version)
			} else {
				facts = append(facts, "version unknown")
			}
			if st.UpdateError != nil {
				facts = append(facts, "update error: "+*st.UpdateError)
			}
		}
		fmt.Fprintf(w, "%s\thost\t%s\t%s\n", h.Name, h.Name, strings.Join(facts, ", "))
		if st == nil {
			continue
		}
		for _, g := range st.Gpus {
			fmt.Fprintf(w, "%s\tgpu\t%s\t%s\n", h.Name, g.Name, gpuText(g))
		}
		for _, e := range st.Engines {
			fmt.Fprintf(w, "%s\tengine\t%s\t%s\n", h.Name, e, engineState(*st, e))
		}
		for _, f := range st.ModelFiles {
			fmt.Fprintf(w, "%s\tfile\t%s\t%s\n", h.Name, f.Path, fileText(f))
		}
	}
	return w.Flush()
}

// gpuText tells the memory and the use of a GPU. A value that the host
// cannot read is "?".
func gpuText(g magiapi.AdminInferenceGpu) string {
	known := func(v *uint64) string {
		if v == nil {
			return "?"
		}
		return fmt.Sprint(*v)
	}
	s := fmt.Sprintf("%s/%s MiB used", known(g.UsedMib), known(g.TotalMib))
	if g.Util != nil {
		s += fmt.Sprintf(", use %d%%", *g.Util)
	}
	return s
}

// engineState tells if the engine of a host is the loaded one: the host
// runs it or starts it next, in the state of the host.
func engineState(st magiapi.AdminInferenceStatus, engine string) string {
	if engine != st.Model {
		return "not loaded"
	}
	s := "loaded, " + st.State
	if st.EngineMib != nil {
		s += fmt.Sprintf(", %d MiB", *st.EngineMib)
	}
	return s
}

// fileText tells the format, the size, the short hash, the directory, and
// the engines of a model file.
func fileText(f magiapi.AdminModelFile) string {
	hash := f.State
	if f.Sha256 != nil {
		hash = "sha256 " + shortHash(*f.Sha256)
	}
	if f.Error != nil {
		hash += ": " + *f.Error
	}
	s := fmt.Sprintf("%s, %s, %s, in %s", f.Format, sizeText(f.Size), hash, f.Dir)
	if len(f.Engines) > 0 {
		s += ", engines " + strings.Join(f.Engines, ",")
	}
	return s
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// sizeText gives a size in GiB, or in MiB below 1 GiB.
func sizeText(n uint64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
