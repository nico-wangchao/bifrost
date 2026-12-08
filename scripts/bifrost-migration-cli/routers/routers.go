// Package routers moves the routing rules and Complexity Router settings a Bifrost config.json or
// Helm values file still declares into model routers, writing a new file next to the original.
//
// A gateway with a config store already turns the rules saved there into model routers when it
// starts (the routing_rules_to_model_routers migration). The routers written here are the ones that
// migration makes, read from the same database with the same code, so the file and the database
// agree on every router's id, priority and settings, and the first start after the upgrade adopts
// the routers instead of fighting them. A file whose gateway keeps no config store is converted from
// the file alone.
package routers

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Options are the routers command's flags.
type Options struct {
	ConfigPath string // --config: the config.json to migrate
	ValuesPath string // --values: the Helm values file to migrate
	ConfigDB   string // --config-db: a SQLite file or a Postgres URL; found from config.json when empty
	FileOnly   bool   // --file-only: convert from the file alone, for a gateway whose store keeps nothing between starts
	OutPath    string // --out: where to write; <name>.migrated<ext> next to the input when empty
	DryRun     bool   // --dry-run, or DRY_RUN=1: print the plan and write nothing
	Print      bool   // --print: print only the model routers, to paste where the file cannot be rewritten
}

// usage is printed for -h and for a flag error.
const usage = `Usage: bifrost-migration-cli routers (--config <config.json> | --values <values.yaml>) [flags]

Moves governance.routing_rules and governance.complexity_analyzer_config (Helm:
bifrost.governance.routingRules and complexityAnalyzerConfig) into model routers, and writes the
result to a new file. The input file is never changed.

Flags:
`

// ParseOptions reads the routers command's flags from args (the arguments after "routers").
func ParseOptions(args []string, output io.Writer) (Options, error) {
	var opts Options
	fs := flag.NewFlagSet("routers", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprint(output, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.ConfigPath, "config", "", "the config.json to migrate")
	fs.StringVar(&opts.ValuesPath, "values", "", "the Helm values file to migrate")
	fs.StringVar(&opts.ConfigDB, "config-db", "", "the config store: a SQLite file or a postgres:// URL (found from config.json when omitted; required for --values)")
	fs.BoolVar(&opts.FileOnly, "file-only", false, "convert from the file alone, for a gateway whose config store keeps nothing between starts")
	fs.StringVar(&opts.OutPath, "out", "", "where to write the result (default: <name>.migrated<ext> next to the input)")
	fs.BoolVar(&opts.DryRun, "dry-run", os.Getenv("DRY_RUN") == "1", "print the plan and write nothing (also DRY_RUN=1)")
	fs.BoolVar(&opts.Print, "print", false, "print only the model routers, to paste where the file cannot be rewritten")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	switch {
	case opts.ConfigPath == "" && opts.ValuesPath == "":
		return opts, errors.New("pass --config <config.json> or --values <values.yaml>")
	case opts.ConfigPath != "" && opts.ValuesPath != "":
		return opts, errors.New("pass --config or --values, not both")
	case opts.FileOnly && opts.ConfigDB != "":
		return opts, errors.New("--file-only reads no config store, so it cannot be used with --config-db")
	}
	return opts, nil
}

// Run migrates the file opts names and writes the report to out.
func Run(ctx context.Context, opts Options, out io.Writer) error {
	input := opts.ConfigPath
	if input == "" {
		input = opts.ValuesPath
	}
	data, err := os.ReadFile(input)
	if err != nil {
		return fmt.Errorf("read %s: %w", input, err)
	}
	var doc document
	if opts.ConfigPath != "" {
		doc, err = parseJSONDocument(data)
	} else {
		doc, err = parseYAMLDocument(data)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", input, err)
	}
	decl := doc.declared()
	if !decl.hasRoutingRules && !decl.hasComplexity {
		fmt.Fprintf(out, "nothing to migrate: %s declares no routing rules and no Complexity Router settings\n", input)
		return nil
	}

	var p *plan
	if source, ok, err := findStore(opts, decl, input); err != nil {
		return err
	} else if ok {
		fmt.Fprintf(out, "config store: %s, read-only\n", source.label)
		stored, err := readStore(ctx, source)
		if err != nil {
			return err
		}
		p, err = planFromStore(decl, stored)
		if err != nil {
			return err
		}
	} else {
		if decl.storeDisabled {
			fmt.Fprintln(out, "WARN this gateway runs without a config store (config_store.enabled is false); model routers load only with one, so the routers below route nothing until a config store is enabled")
		}
		fmt.Fprintln(out, "config store: none read; converting from the file alone")
		p, err = planFromFile(decl)
		if err != nil {
			return err
		}
	}
	for _, line := range p.lines {
		fmt.Fprintln(out, line)
	}

	if opts.Print {
		rendered, err := doc.renderRouters(p.routers)
		if err != nil {
			return err
		}
		_, err = out.Write(rendered)
		return err
	}
	result, err := doc.apply(p)
	if err != nil {
		return fmt.Errorf("write the migrated file: %w", err)
	}
	if opts.DryRun {
		fmt.Fprintln(out, "dry run: nothing written")
		return nil
	}
	outPath := opts.OutPath
	if outPath == "" {
		outPath = migratedPath(input)
	}
	if same, err := samePath(input, outPath); err != nil {
		return err
	} else if same {
		return fmt.Errorf("--out %s is the input file, which is kept as it is for a rollback: write the result elsewhere", outPath)
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(input); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.WriteFile(outPath, result, mode); err != nil {
		return fmt.Errorf("write %s: %w", outPath, err)
	}
	fmt.Fprintf(out, "wrote %s (%s unchanged)\n\n", outPath, input)
	fmt.Fprint(out, nextSteps(opts, input, outPath))
	return nil
}

// migratedPath is input with ".migrated" before its extension.
func migratedPath(input string) string {
	ext := filepath.Ext(input)
	return strings.TrimSuffix(input, ext) + ".migrated" + ext
}

// samePath reports whether a and b name the same file.
func samePath(a, b string) (bool, error) {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	if absA == absB {
		return true, nil
	}
	infoA, errA := os.Stat(absA)
	infoB, errB := os.Stat(absB)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB), nil
}

// nextSteps tells the operator what to do with the written file.
func nextSteps(opts Options, input, output string) string {
	if opts.ValuesPath != "" {
		return fmt.Sprintf(`next:
  1. diff %s %s
  2. helm upgrade <release> <chart> --version <new chart version> -f %s
     The new values need the new chart: keep %s for a rollback to the current one.
`, input, output, output, input)
	}
	return fmt.Sprintf(`next:
  1. diff %s %s
  2. stop the gateway, and keep %s for a rollback to the current version
  3. put %s in its place as config.json and start the new version
`, input, output, input, output)
}
