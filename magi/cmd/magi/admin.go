package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// admin runs the commands "admin <command>".
func (c *cli) admin(args []string) error {
	if len(args) > 0 && args[0] == "model-file" {
		return c.adminModelFile(args[1:])
	}
	if len(args) > 0 && args[0] == "reset-need" {
		return c.adminResetNeed(args[1:])
	}
	if len(args) == 0 || (args[0] != "hosts" && args[0] != "models") {
		return errors.New("admin hosts [-json] | admin models [-json] | admin model-file FILE [-name NAME] | admin reset-need MODEL")
	}
	fs := flag.NewFlagSet("admin "+args[0], flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	res, err := c.magi.AdminInferenceHosts(c.ctx, magiapi.AdminInferenceHostsRequest{})
	if err != nil {
		return err
	}
	if args[0] == "models" {
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"placement": res.Placement, "models": res.Models})
		}
		if err := printPlacement(os.Stdout, res.Placement); err != nil {
			return err
		}
		fmt.Println()
		return printModels(os.Stdout, res.Models)
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(res.Hosts)
	}
	if res.Release != nil {
		fmt.Printf("Inference host release: %s\n", *res.Release)
	}
	if len(res.Hosts) == 0 {
		fmt.Println("No inference host connected to this Magi since it started.")
	} else if err := printHosts(os.Stdout, res.Hosts); err != nil {
		return err
	}
	if len(res.Models) == 0 {
		return nil
	}
	fmt.Println()
	return printModels(os.Stdout, res.Models)
}

// printPlacement prints the last round of the placement controller: the
// model and the host of each role, in the order of importance, then the
// last moves and the incidents, the newest first.
func printPlacement(out io.Writer, p magiapi.AdminPlacement) error {
	if p.AtMs == nil {
		_, err := fmt.Fprintln(out, "The placement controller did not run yet.")
		return err
	}
	fmt.Fprintf(out, "Placement of %s:\n", time.UnixMilli(int64(*p.AtMs)).Format("15:04:05"))
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROLE\tIMPORTANCE\tSTATE\tMODEL\tHOST\tREASON")
	for _, r := range p.Roles {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", r.Role, r.Importance, r.State, orDash(r.Model), orDash(r.Host), orDash(r.Reason))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if len(p.Moves) > 0 {
		fmt.Fprintln(out, "\nLast moves:")
		w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "TIME\tROLE\tMODEL\tHOST\tREASON")
		for _, m := range p.Moves {
			reason := m.Reason
			if m.Error != nil {
				reason += "; failed: " + *m.Error
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", time.UnixMilli(int64(m.AtMs)).Format("15:04:05"), m.Role, m.Model, m.Host, reason)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if len(p.Incidents) > 0 {
		fmt.Fprintln(out, "\nIncidents:")
		for _, inc := range p.Incidents {
			state := "open"
			if inc.EndedMs != nil {
				state = "ended " + time.UnixMilli(int64(*inc.EndedMs)).Format("15:04:05")
			}
			repair := "none yet"
			if len(inc.Repair) > 0 {
				repair = strings.Join(inc.Repair, "; ")
			}
			fmt.Fprintf(out, "%s %s (%s): %s Repair: %s.\n", time.UnixMilli(int64(inc.SinceMs)).Format("15:04:05"), inc.Subject, state, inc.Message, repair)
		}
	}
	return nil
}

// orDash gives the text, or "-" for none.
func orDash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

// printModels prints one line for each model of the inference hosts: its
// engine, its pin, the memory that it needs (measured by the hosts, or set
// by an operator), and its hosts.
func printModels(out io.Writer, models []magiapi.AdminPlacedModel) error {
	if len(models) == 0 {
		_, err := fmt.Fprintln(out, "The model catalog has no model of the inference hosts.")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "MODEL\tENGINE\tON\tPIN\tNEEDS\tHOSTS")
	for _, m := range models {
		on, pin, need := "on", "-", "?"
		if !m.Enabled {
			on = "off"
		}
		if m.Pin != nil {
			pin = *m.Pin
		}
		if m.NeedMib != nil {
			need = fmt.Sprintf("%d MiB", *m.NeedMib)
			if m.NeedMeasured != nil && *m.NeedMeasured {
				need += " (measured)"
			} else if m.NeedMeasured != nil {
				need += " (set)"
			}
		}
		hosts := "none"
		if len(m.Hosts) > 0 {
			var hs []string
			for _, h := range m.Hosts {
				hs = append(hs, h.Name+": "+modelHostText(h))
			}
			hosts = strings.Join(hs, "; ")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", m.Name, m.Model, on, pin, need, hosts)
	}
	return w.Flush()
}

// modelHostText tells the state of a host for a model.
func modelHostText(h magiapi.AdminModelHost) string {
	free := ""
	if h.FreeMib != nil {
		free = fmt.Sprintf(", %d MiB free", *h.FreeMib)
	}
	switch h.State {
	case "ready":
		return fmt.Sprintf("loaded, %d in flight", h.InFlight)
	case "starting":
		return "loading"
	case "room":
		return "can load" + free
	case "no_room":
		return "no room" + free
	case "busy":
		return "busy with the work of its owner"
	}
	return h.State
}

// printHosts prints one table: for each host a line of the host, then a
// line for each GPU, engine, download, and model file.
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
			facts = append(facts, state, fmt.Sprintf("%d in flight", st.InFlight), "loaded "+loadedText(st.Engines))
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
			fmt.Fprintf(w, "%s\tengine\t%s\t%s\n", h.Name, e.Model, engineText(e))
		}
		for _, d := range st.Downloads {
			fmt.Fprintf(w, "%s\tdownload\t%s\t%s\n", h.Name, d.Path, downloadText(d))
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

// loaded tells if an engine is loaded: it runs or it starts.
func loaded(e magiapi.AdminInferenceEngine) bool { return e.State == "ready" || e.State == "starting" }

// loadedText gives the base models of the loaded engines, or "none".
func loadedText(engines []magiapi.AdminInferenceEngine) string {
	var out []string
	for _, e := range engines {
		if loaded(e) {
			out = append(out, e.Model)
		}
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, ", ")
}

// engineText tells the state of an engine of a host: a loaded engine with
// its GPU memory, its requests, and the end of its hold; an other engine
// with why it stopped.
func engineText(e magiapi.AdminInferenceEngine) string {
	if !loaded(e) {
		s := "not loaded"
		if e.State == "stopping" {
			s += ", stopping"
		}
		if e.Reason != nil {
			s += ": " + *e.Reason
		}
		return s
	}
	s := "loaded, " + e.State
	if e.UsedMib != nil {
		s += fmt.Sprintf(", %d MiB", *e.UsedMib)
		if e.UsedMeasure != nil {
			s += " (" + *e.UsedMeasure + ")"
		}
	} else if e.NeedMib != nil {
		s += fmt.Sprintf(", needs %d MiB", *e.NeedMib)
	}
	s += fmt.Sprintf(", %d in flight", e.InFlight)
	if e.HoldUntilMs != nil {
		s += ", hold until " + time.UnixMilli(int64(*e.HoldUntilMs)).Format("15:04:05")
	}
	return s
}

// downloadText tells the progress of a download and the engines that wait
// for it.
func downloadText(d magiapi.AdminInferenceDownload) string {
	return fmt.Sprintf("%s of %s, sha256 %s, for %s", sizeText(d.Done), sizeText(d.Total), shortHash(d.Sha256), strings.Join(d.Models, ","))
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

// adminResetNeed removes the GPU memory need that the model catalog
// learned for a model (admin-reset-need).
func (c *cli) adminResetNeed(args []string) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("admin reset-need MODEL")
	}
	res, err := c.magi.AdminResetNeed(c.ctx, magiapi.AdminResetNeedRequest{Name: args[0]})
	if err != nil {
		return err
	}
	if res.WasMib == nil {
		fmt.Printf("%s had no learned need.\n", res.Name)
		return nil
	}
	fmt.Printf("Reset the learned need of %s (the measure was %d MiB). A gpu_used measure sets it again only from an engine that starts after the reset; a per-process measure sets it at once.\n", res.Name, *res.WasMib)
	return nil
}

// modelFilePart is the size of a part of "admin model-file": the part of
// get-model-file, so that each part of a host download reads one artifact.
const modelFilePart = 8 << 20

// adminModelFile puts a model file in the artifacts in parts
// (put-model-file-part, put-model-file), and prints the file of a load as
// JSON. A model file is larger than one artifact.
func (c *cli) adminModelFile(args []string) error {
	fs := flag.NewFlagSet("admin model-file", flag.ContinueOnError)
	name := fs.String("name", "", "the name of the file (default: the base name of FILE)")
	// The flags can come after FILE.
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("admin model-file FILE [-name NAME]")
	}
	path := args[0]
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" {
		*name = filepath.Base(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	sum := sha256.New()
	buf := make([]byte, modelFilePart)
	var parts []string
	var done int64
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			sum.Write(buf[:n])
			res, perr := c.magi.PutModelFilePart(c.ctx, magiapi.PutModelFilePartRequest{Body: buf[:n]})
			if perr != nil {
				return fmt.Errorf("part %d: %w", len(parts), perr)
			}
			parts = append(parts, res.Digest)
			done += int64(n)
			fmt.Fprintf(os.Stderr, "\r%d of %d MiB", done>>20, fi.Size()>>20)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr)
	if len(parts) == 0 {
		return fmt.Errorf("%s is empty", path)
	}
	ref, err := c.magi.PutModelFile(c.ctx, magiapi.PutModelFileRequest{Name: *name, Sha256: hex.EncodeToString(sum.Sum(nil)), Parts: parts})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(ref)
}
