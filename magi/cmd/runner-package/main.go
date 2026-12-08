// Command runner-package builds the packages of a program of the fleet
// (runner.Programs) from a repository: <binary>-<os>-<arch>.tar.gz for each
// platform of the program.
//
//	go run ./cmd/runner-package -src .. -out OUTDIR [-program runner|inference] [-platforms linux/arm64,...]
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/catalystcommunity/magi/lib/selfupdate"
	"github.com/catalystcommunity/magi/magi/runner"
)

func main() {
	src := flag.String("src", "..", "repository root")
	out := flag.String("out", "", "output directory")
	program := flag.String("program", runner.RunnerProgram.Name, "the program: runner or inference")
	platforms := flag.String("platforms", "", "comma-separated os/arch list (default: all platforms of the program)")
	flag.Parse()
	p, ok := runner.Programs[*program]
	if !ok {
		fmt.Fprintf(os.Stderr, "runner-package: no program %q\n", *program)
		os.Exit(2)
	}
	if *out == "" {
		fmt.Fprintln(os.Stderr, "runner-package: -out is required")
		os.Exit(2)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "runner-package:", err)
		os.Exit(1)
	}
	list := p.Platforms
	if *platforms != "" {
		list = strings.Split(*platforms, ",")
	}
	for _, pl := range list {
		goos, arch, ok := strings.Cut(strings.TrimSpace(pl), "/")
		if !ok {
			fmt.Fprintf(os.Stderr, "runner-package: bad platform %q\n", pl)
			os.Exit(2)
		}
		b, err := p.PackBytes(*src, goos, arch)
		if err != nil {
			fmt.Fprintln(os.Stderr, "runner-package:", err)
			os.Exit(1)
		}
		f := filepath.Join(*out, p.File(goos, arch))
		if err := os.WriteFile(f, b, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "runner-package:", err)
			os.Exit(1)
		}
		fmt.Printf("%s/%s %s %s\n", goos, arch, selfupdate.Digest(b), f)
	}
}
