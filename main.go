package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `Usage: losa-updater <command> [options]

Configured clients
  daemon              Continuously sync configured clients
  sync                Sync configured clients once
  status              Report saved sync progress without network access
  check               Check upstream and storage for pending updates
  verify-downloads    Verify managed destination files against stored hashes

Legacy tools
  download-all <region> <output>    Download once to a local folder
  check-updates <region>            Check a local download workflow
  parse <file-or-url>               Describe an IOP archive
  list <file-or-url>                List an IOP archive entry
  extract <file-or-url> <folder>    Extract an IOP archive entry
  verify <file-or-url>              Verify an IOP archive
  parse-patch-cfg <file>            Parse a plain patch manifest
  parse-ini <file>                  Parse an autoupgrade INI
  regions                           List legacy region presets
  get-patch-info <region>           Show a region preset
  get-patch-urls <region>           Show common patch URLs

Run a command with --help for its options.
`

func main() {
	configureLogging()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("command failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("missing command")
	}
	command, args := args[0], args[1:]
	switch command {
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	case "daemon", "sync", "status", "check":
		return configuredCommand(ctx, command, args)
	case "verify-downloads":
		for _, arg := range args {
			name, _, _ := strings.Cut(arg, "=")
			if name == "--config" || name == "-config" || name == "--client" || name == "-client" {
				return configuredCommand(ctx, command, args)
			}
		}
		for _, arg := range args {
			if arg == "--db-path" || strings.HasPrefix(arg, "--db-path=") ||
				arg == "--output" || strings.HasPrefix(arg, "--output=") {
				return legacySyncCommand(ctx, command, args)
			}
			if _, ok := regions[strings.ToLower(arg)]; ok {
				return legacySyncCommand(ctx, command, args)
			}
		}
		return configuredCommand(ctx, command, args)
	case "download-all", "check-updates":
		return legacySyncCommand(ctx, command, args)
	case "parse", "list", "extract", "verify":
		return archiveCommand(ctx, command, args)
	case "parse-ini", "parse-patch-cfg", "regions", "get-patch-info", "get-patch-urls":
		return inspectionCommand(command, args)
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func configuredCommand(ctx context.Context, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	file := flags.String("config", "", "JSON configuration file (defaults to LOSA_CONFIG_JSON or updater.json)")
	client := flags.String("client", "", "sync or inspect only this client")
	var checkTimeout time.Duration
	if command == "check" {
		flags.DurationVar(&checkTimeout, "timeout", time.Minute, "maximum time for the live check")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s takes no positional arguments", command)
	}
	cfg, err := configuredInput(*file)
	if err != nil {
		return err
	}
	selected := make([]clientConfig, 0, len(cfg.Clients))
	for _, c := range cfg.Clients {
		if *client == "" || strings.EqualFold(c.Name, *client) {
			selected = append(selected, c)
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("unknown client %q", *client)
	}
	if command == "check" {
		if checkTimeout <= 0 {
			return fmt.Errorf("timeout must be positive")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, checkTimeout)
		defer cancel()
	}
	if command == "sync" || command == "daemon" {
		if err := os.MkdirAll(cfg.StateDir, 0750); err != nil {
			return err
		}
	}
	daemon := command == "daemon"
	action := command
	if daemon {
		action = "sync"
	}
	if command == "verify-downloads" {
		action = "verify"
	}
	results := make(chan error, len(selected))
	for _, c := range selected {
		go func() {
			statePath := filepath.Join(cfg.StateDir, strings.ToLower(c.Name)+".json")
			err := startClient(ctx, statePath, c, syncOptions{action: action}, daemon)
			if err != nil {
				err = fmt.Errorf("%s: %w", c.Name, err)
				if daemon {
					slog.Error("client stopped", "error", err)
				}
			}
			results <- err
		}()
	}
	var errs []error
	for range selected {
		errs = append(errs, <-results)
	}
	return errors.Join(errs...)
}

func configuredInput(filename string) (configuration, error) {
	if filename != "" {
		return readConfig(filename)
	}
	if value := os.Getenv("LOSA_CONFIG_JSON"); value != "" {
		base, err := os.Getwd()
		if err != nil {
			return configuration{}, err
		}
		cfg, err := decodeConfig(strings.NewReader(value), base)
		if err != nil {
			return cfg, fmt.Errorf("LOSA_CONFIG_JSON: %w", err)
		}
		return cfg, nil
	}
	return readConfig("updater.json")
}

type repeatedFlag []string

func (f *repeatedFlag) String() string { return strings.Join(*f, ", ") }
func (f *repeatedFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

// The legacy CLI allowed positional arguments before or after options.
func parseLegacyFlags(flags *flag.FlagSet, args []string) error {
	var options, positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		options = append(options, arg)
		name, _, assigned := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if assigned {
			continue
		}
		if option := flags.Lookup(name); option != nil {
			boolean, ok := option.Value.(interface{ IsBoolFlag() bool })
			if (!ok || !boolean.IsBoolFlag()) && i+1 < len(args) {
				i++
				options = append(options, args[i])
			}
		}
	}
	return flags.Parse(append(append(options, "--"), positionals...))
}

func legacySyncCommand(ctx context.Context, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	stateFile := flags.String("db-path", "", "Go state file (default .losa-state/<region>.json)")
	output := flags.String("output", "", "local output folder for check or verify")
	override := flags.String("url", "", "custom patch base or manifest URL")
	manifest := flags.String("manifest-url", "", "custom manifest URL")
	noExtract := flags.Bool("no-extract", false, "keep original IOP archives")
	dry := flags.Bool("dry-run", false, "report updates without downloading")
	noProgress := flags.Bool("no-progress", false, "suppress periodic progress logs")
	max := flags.Int("max", 0, "maximum number of files to update")
	parallel := flags.Int("parallel", 5, "parallel downloads")
	var include, exclude, onlyExt repeatedFlag
	flags.Var(&include, "filter", "include wildcard pattern (repeatable)")
	flags.Var(&exclude, "exclude", "exclude wildcard pattern (repeatable)")
	flags.Var(&onlyExt, "only-ext", "include extension (repeatable)")
	if err := parseLegacyFlags(flags, args); err != nil {
		return err
	}
	args = flags.Args()
	wanted := 1
	if command == "download-all" {
		wanted = 2
	}
	if command == "verify-downloads" && len(args) == 0 {
		args = []string{"korea"}
	}
	if len(args) != wanted || *max < 0 {
		return fmt.Errorf("invalid arguments for %s; see --help", command)
	}
	region := strings.ToLower(args[0])
	if _, ok := regions[region]; !ok {
		return fmt.Errorf("unknown region %q", region)
	}
	if *stateFile == "" {
		*stateFile = filepath.Join(".losa-state", region+".json")
	}
	c := clientConfig{
		Name: region, Region: region, ManifestURL: *manifest, Mode: "extract",
		Storage: storageConfig{Type: "local"},
		Include: include, Exclude: exclude, OnlyExt: onlyExt, Parallel: *parallel,
	}
	if *override != "" {
		u, err := httpURL(*override)
		if err != nil {
			return err
		}
		lowerPath := strings.ToLower(u.Path)
		if strings.HasSuffix(lowerPath, ".cfg") || strings.HasSuffix(lowerPath, ".iop") {
			if c.ManifestURL == "" {
				c.ManifestURL = *override
			}
			u.Path, u.RawPath = path.Dir(u.Path)+"/", ""
			u.RawQuery, u.ForceQuery = "", false
		}
		c.PatchURL = u.String()
	}
	if wanted == 2 {
		*output = args[1]
	} else if *output == "" || !*noExtract {
		state, err := readState(*stateFile)
		if err != nil {
			return err
		}
		if *output == "" {
			*output = state.Storage.Folder
		}
		if state.Mode != "" {
			c.Mode = state.Mode
		}
	}
	if *output == "" {
		*output = "."
	}
	folder, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	c.Storage.Folder = folder
	if *noExtract {
		c.Mode = "mirror"
	}
	if err := c.prepare(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*stateFile), 0750); err != nil {
		return err
	}
	action := "sync"
	switch {
	case command == "verify-downloads":
		action = "verify"
	case command == "check-updates" || *dry:
		action = "check"
	}
	return startClient(ctx, *stateFile, c, syncOptions{action: action, max: *max, quietProgress: *noProgress}, false)
}

func archiveCommand(ctx context.Context, command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	region := flags.String("region", "", "legacy region password preset")
	password := flags.String("password", "", "custom IOP password")
	passwordEnv := flags.String("password-env", "", "environment variable holding the IOP password")
	asJSON := flags.Bool("json", false, "print list as JSON")
	dry := flags.Bool("dry-run", false, "inspect archive without extracting")
	if err := parseLegacyFlags(flags, args); err != nil {
		return err
	}
	wanted := 1
	if command == "extract" {
		wanted = 2
	}
	if flags.NArg() != wanted {
		return fmt.Errorf("invalid arguments for %s; see --help", command)
	}
	var passwords []string
	if *region != "" {
		info, ok := regions[strings.ToLower(*region)]
		if !ok {
			return fmt.Errorf("unknown region %q", *region)
		}
		passwords = info.Passwords
	}
	if *passwordEnv != "" {
		*password = os.Getenv(*passwordEnv)
		if *password == "" {
			return fmt.Errorf("set environment variable %s for the IOP password", *passwordEnv)
		}
	}
	if *password != "" {
		passwords = append([]string{*password}, passwords...)
	}
	source := flags.Arg(0)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var input *os.File
	if address, err := httpURL(source); err == nil {
		file, err := remoteFile(ctx, source, maxIOPExpansion)
		if err != nil {
			return err
		}
		defer file.cleanup()
		input, source = file.File, address.Path
	} else {
		var err error
		input, err = os.Open(source)
		if err != nil {
			return err
		}
		defer input.Close()
	}
	out, err := newTemporaryFile()
	if err != nil {
		return err
	}
	defer out.cleanup()
	hint := ""
	if strings.HasSuffix(strings.ToLower(source), ".iop") {
		hint = filepath.Base(source)
	}
	entry, err := decodeIOP(ctx, input, hint, passwords, out.File, maxIOPExpansion)
	if err != nil {
		return err
	}
	switch command {
	case "list":
		if *asJSON {
			return printJSON([]string{entry.Name})
		}
		fmt.Println(entry.Name)
	case "extract":
		if !*dry {
			if isINIPath(entry.Name) {
				if err := decodeINIFile(out.File, entry.Size); err != nil {
					return err
				}
			}
			store, err := openStorage(ctx, storageConfig{Type: "local", Folder: flags.Arg(1)}, true)
			if err != nil {
				return err
			}
			defer store.Close()
			if _, err := out.Seek(0, 0); err != nil {
				return err
			}
			if _, err := store.Put(ctx, entry.Name, out.File, entry.Size); err != nil {
				return err
			}
		}
		fmt.Println(filepath.Join(flags.Arg(1), filepath.FromSlash(entry.Name)))
	case "verify":
		fmt.Printf("Verified %s (%d bytes, CRC32 %08x)\n", entry.Name, entry.Size, entry.CRC)
	case "parse":
		return printJSON(map[string]any{"success": true, "files": []iopEntry{entry}, "fileList": []string{entry.Name}})
	}
	return nil
}

func inspectionCommand(command string, args []string) error {
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		fmt.Print(usage)
		return nil
	}
	if command == "regions" && len(args) == 0 {
		return printJSON(regions)
	}
	if len(args) != 1 {
		return fmt.Errorf("invalid arguments for %s; see --help", command)
	}
	if command == "get-patch-info" || command == "get-patch-urls" {
		info, ok := regions[strings.ToLower(args[0])]
		if !ok {
			return fmt.Errorf("unknown region %q", args[0])
		}
		if command == "get-patch-info" {
			return printJSON(info)
		}
		base, _ := url.Parse(info.PatchURL)
		addresses := make(map[string]string)
		for _, name := range []string{"server_patch.cfg.iop", "rs.iop", "map.iop", "ver.iop"} {
			addresses[name] = resourceURL(base, name)
		}
		return printJSON(addresses)
	}
	file, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer file.Close()
	if command == "parse-patch-cfg" {
		entries, err := parseManifest(file)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"count": len(entries), "files": entries})
	}
	sections, err := parseINI(file)
	if err != nil {
		return err
	}
	info := make(map[string]any)
	for _, key := range []string{"patch_url", "login_url", "client_name", "new_version", "bforce_update", "client_list"} {
		info[key] = sections["autoupgrade_info"][key]
	}
	if info["bforce_update"] == "" {
		info["bforce_update"] = "0"
	}
	if url, ok := sections["autoupgrade_info"]["admin_patch_url"]; ok {
		info["admin_patch_url"] = url
	}
	servers := make([]map[string]any, 0)
	for i := 0; ; i++ {
		server, ok := sections[fmt.Sprintf("server%d", i)]
		if !ok {
			break
		}
		name := server["name"]
		if name == "" {
			name = fmt.Sprintf("Server%d", i)
		}
		port, _ := strconv.Atoi(server["port"])
		servers = append(servers, map[string]any{"name": name, "ip": server["ip"], "port": port})
	}
	info["servers"] = servers
	return printJSON(info)
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
