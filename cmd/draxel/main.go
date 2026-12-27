package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/draxel/draxel/frontend"
	"github.com/draxel/draxel/transpiler"
	"github.com/draxel/draxel/version"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/frontend/gateway/grpcclient"
	"github.com/moby/buildkit/util/appcontext"
)

func main() {
	var (
		showVersion bool
		dumpLLB     bool
		file        string
		target      string
	)
	flag.BoolVar(&showVersion, "version", false, "print version information and exit")
	flag.BoolVar(&dumpLLB, "dump-llb", false, "transpile a local workflow file and write LLB protobuf to stdout")
	flag.StringVar(&file, "file", "", "path to GitHub Actions workflow YAML (used with -dump-llb)")
	flag.StringVar(&target, "target", "", "target job ID to transpile (used with -dump-llb)")
	flag.Parse()

	if showVersion {
		fmt.Printf("%s %s %s\n", version.Package, version.Version, version.Revision)
		return
	}

	ctx := appcontext.Context()

	if dumpLLB {
		if file == "" {
			file = ".github/workflows/ci.yml"
		}
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "draxel: failed to read %s: %v\n", file, err)
			os.Exit(1)
		}
		st, err := transpiler.Transpile(ctx, data, llb.Local("context"), transpiler.Options{
			WorkflowPath: file,
			TargetJob:    target,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "draxel: transpile failed: %v\n", err)
			os.Exit(1)
		}
		def, err := st.Marshal(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "draxel: marshal LLB failed: %v\n", err)
			os.Exit(1)
		}
		if err := llb.WriteTo(def, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "draxel: write LLB failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := grpcclient.RunFromEnvironment(ctx, frontend.BuildFunc()); err != nil {
		fmt.Fprintf(os.Stderr, "draxel: %+v\n", err)
		os.Exit(1)
	}
}
