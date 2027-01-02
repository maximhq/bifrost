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
bifrost.governance.routingRules and complexityAnalyzerConfig) into model routers, updates custom role
permissions and data scopes, and writes the result to a new file. The input file is never changed.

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

// Run migrates the file opts names. The report goes to stdout, or to stderr with --print, which
// keeps stdout for the routers alone.
func Run(ctx context.Context, opts Options, stdout, stderr io.Writer) error {
	out := stdout
	if opts.Print {
		out = stderr
	}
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
	roles := planRoles(decl.roles)
	noRuleConversion := !decl.hasRoutingRules && !decl.hasComplexity
	if noRuleConversion && len(roles) == 0 && !decl.setsTierBoundaries() {
		fmt.Fprintf(out, "nothing to migrate: %s declares no removed routing settings or role references\n", input)
		return nil
	}

	outPath := opts.OutPath
	if outPath == "" {
		outPath = migratedPath(input)
	}
	// Only rule conversion needs to read the store. Still locate it for role
	// and tier boundary edits so --out cannot overwrite its files.
	var source storeSource
	fromStore := false
	if noRuleConversion {
		source, _, _ = findStore(opts, decl, input)
	} else {
		var err error
		if source, fromStore, err = findStore(opts, decl, input); err != nil {
			return err
		}
	}
	if !opts.Print && !opts.DryRun {
		if err := checkOutPath(outPath, input, source); err != nil {
			return err
		}
	}

	var p *plan
	switch {
	case noRuleConversion:
		p = &plan{}
	case fromStore:
		fmt.Fprintf(out, "config store: %s, read-only\n", source.label)
		stored, err := readStore(ctx, source)
		if err != nil {
			return err
		}
		p, err = planFromStore(decl, stored)
		if err != nil {
			return err
		}
	default:
		if decl.storeDisabled {
			fmt.Fprintln(out, "WARN this gateway runs without a config store (config_store.enabled is false); model routers load only with one, so the routers below route nothing until a config store is enabled")
		}
		fmt.Fprintln(out, "config store: none read; converting from the file alone")
		p, err = planFromFile(decl)
		if err != nil {
			return err
		}
	}
	p.removeTierBoundaries(decl)
	p.roles = roles
	for _, edit := range roles {
		scope := "keep the current Routers scope"
		if edit.scope != "" {
			scope = "set entity_dac.Routers to " + edit.scope
		}
		p.add("PLAN role %q (governance.roles[%d]): merge RoutingRules permissions into Routers, remove entity_dac.RoutingRules and %s",
			decl.roles[edit.index].Name, edit.index, scope)
	}
	for _, line := range p.lines {
		fmt.Fprintln(out, line)
	}

	if opts.Print {
		// With no routers to add there is nothing to paste: an empty list would make a gateway
		// whose source of truth is config.json delete every stored router.
		if len(p.routers) > 0 {
			rendered, err := doc.renderRouters(p.routers)
			if err != nil {
				return err
			}
			if _, err := stdout.Write(rendered); err != nil {
				return err
			}
		}
		fmt.Fprint(out, printSteps(p, decl, input))
		return nil
	}
	result, err := doc.apply(p)
	if err != nil {
		return fmt.Errorf("write the migrated file: %w", err)
	}
	if opts.DryRun {
		fmt.Fprintln(out, "dry run: nothing written")
		return nil
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(input); err == nil {
		mode = info.Mode().Perm()
	}
	if err := writeAtomic(outPath, result, mode); err != nil {
		return fmt.Errorf("write %s: %w", outPath, err)
	}
	fmt.Fprintf(out, "wrote %s (%s unchanged)\n\n", outPath, input)
	var backup *storeSource
	if fromStore {
		backup = &source
	}
	fmt.Fprint(out, nextSteps(opts, input, outPath, backup))
	return nil
}

// printSteps tells the operator what --print leaves for them to do in the file: it prints only the
// new routers, so the priorities the MOVE lines give, which the new routers need free, and the keys
// the REMOVE lines name are set by hand.
func printSteps(p *plan, decl *declared, input string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nnext, by hand in %s:\n", input)
	if len(p.routers) > 0 {
		fmt.Fprintf(&b, "  - add the routers printed on stdout to %s\n", decl.routersKey)
	}
	if len(p.moved) > 0 {
		b.WriteString("  - give each router a MOVE line names the priority it gives, which the routers added need free\n")
	}
	if len(p.previousPriority) > 0 {
		b.WriteString("  - on each moved router set migration.previous_priority to its old file priority to preserve dashboard edits\n")
	}
	if len(p.roles) > 0 {
		b.WriteString("  - apply the PLAN role lines to the roles in governance\n")
	}
	if decl.hasRoutingRules || decl.hasComplexity || len(p.tierBoundaries) > 0 {
		b.WriteString("  - remove the keys the REMOVE lines name\n")
	}
	return b.String()
}

// checkOutPath refuses an output that is the input, which is kept for a rollback, or the SQLite
// config store being read, or its write-ahead log or shared-memory file, which writing would
// destroy. Links to them count as them.
func checkOutPath(outPath, input string, source storeSource) error {
	protected := []struct{ path, what string }{{input, "the input file, which is kept as it is for a rollback"}}
	if source.sqlite != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			protected = append(protected, struct{ path, what string }{source.sqlite + suffix, "a file of the config store"})
		}
	}
	for _, p := range protected {
		same, err := samePath(p.path, outPath)
		if err != nil {
			return err
		}
		if same {
			return fmt.Errorf("--out %s is %s: write the result elsewhere", outPath, p.what)
		}
	}
	return nil
}

// writeAtomic writes data to a temporary file next to path with mode perm and renames it over path,
// so the result has perm even when path already exists, and a failed write leaves path as it was.
func writeAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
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

// nextSteps tells the operator what to do with the written file. store is the config store the
// routers were read from, nil when the file was converted alone. The new version changes a store
// when it first starts: it makes the routers from the rules and moves the routers after them. The
// current version would load both the rules and those routers, so going back takes the store as it
// was too. A store is copied and restored while no gateway has it open.
func nextSteps(opts Options, input, output string, store *storeSource) string {
	if store == nil {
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
	if opts.ValuesPath != "" {
		return fmt.Sprintf(`next:
  1. diff %s %s
  2. back up the config store: the new version changes it when it first starts
     (SQLite: copy config.db with its -wal and -shm files while no gateway pod runs; Postgres: pg_dump)
  3. helm upgrade <release> <chart> --version <new chart version> -f %s
     The new values need the new chart. To roll back, scale the gateway to 0 pods, restore that backup,
     and run helm rollback <release>.
`, input, output, output)
	}
	how := "pg_dump its database"
	if store.sqlite != "" {
		how = fmt.Sprintf("copy %s, and its -wal and -shm files if there are any", store.sqlite)
	}
	return fmt.Sprintf(`next:
  1. diff %s %s
  2. stop the gateway, and back up its config store (%s): the new version changes it when it first starts
  3. put %s in its place as config.json and start the new version
     To roll back, stop the new version, restore that backup and %s, and start the current version.
`, input, output, how, output, input)
}
