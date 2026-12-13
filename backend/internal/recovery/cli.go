package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
)

// Run is the data subcommand, shared by the server executable and the host recovery tool.
func Run(args []string, output io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprintln(output, "DEEIX Chat data: describe|check|export|verify|import (use -h after the command)")
		return err
	}
	command := args[0]
	if command != "describe" && command != "check" && command != "export" && command != "verify" && command != "import" {
		return errors.New("unknown DEEIX Chat data command")
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(output)
	dir := flags.String("directory", "", "new export directory, or existing package to verify/import")
	var target *string
	if command == "import" {
		target = flags.String("target", "", "destination directory to restore into")
	}
	var paths Layout
	if command != "verify" && command != "import" {
		flags.StringVar(&paths.Config, "config", os.Getenv("CONFIG_FILE"), "application YAML")
		flags.StringVar(&paths.Database, "sqlite", "", "host path for the container's SQLite bind mount")
		flags.StringVar(&paths.Storage, "storage", "", "host path for the container's object storage bind mount")
		flags.StringVar(&paths.Compose, "compose", "", "effective Docker Compose file")
		flags.StringVar(&paths.Nginx, "nginx", "", "effective reverse-proxy site file")
		flags.StringVar(&paths.Environment, "environment", "", "private environment file when used by this deployment")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("pass data paths using named options")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	encode := json.NewEncoder(output)
	encode.SetIndent("", "  ")
	if command == "verify" {
		if *dir == "" {
			return errors.New("verify requires --directory")
		}
		manifest, err := Verify(ctx, *dir)
		if err != nil {
			return err
		}
		return encode.Encode(map[string]any{"verified": true, "self_contained": true, "format": manifest.Format,
			"version": manifest.Version, "files": len(manifest.Files), "inventory": manifest.Inventory})
	}
	if command == "import" {
		if *dir == "" || target == nil || *target == "" {
			return errors.New("import requires --directory and --target")
		}
		manifest, err := Import(ctx, *dir, *target)
		if err != nil {
			return err
		}
		return encode.Encode(map[string]any{"imported": true, "format": manifest.Format,
			"version": manifest.Version, "target": *target, "files": len(manifest.Files), "inventory": manifest.Inventory})
	}
	if paths.Config == "" {
		return errors.New("provide the effective application YAML with --config")
	}
	absolute, err := filepath.Abs(paths.Config)
	if err != nil {
		return err
	}
	paths.Config = absolute
	if _, err := fileRecord(paths.Config, ""); err != nil {
		return err
	}
	previous, set := os.LookupEnv("CONFIG_FILE")
	if err = os.Setenv("CONFIG_FILE", paths.Config); err != nil {
		return err
	}
	cfg := config.Load()
	if set {
		_ = os.Setenv("CONFIG_FILE", previous)
	} else {
		_ = os.Unsetenv("CONFIG_FILE")
	}
	if cfg.DatabaseDriver != "sqlite" || cfg.StorageBackend != "local" {
		return errors.New("this recovery profile requires SQLite and local object storage")
	}
	if paths.Database == "" {
		if cfg.SQLiteDSN != "" {
			return errors.New("specify the resolved SQLite file with --sqlite when a custom DSN is configured")
		}
		paths.Database = cfg.SQLitePath
	}
	if paths.Storage == "" {
		paths.Storage = cfg.StorageRootDir
	}
	switch command {
	case "describe":
		return encode.Encode(map[string]any{"format": format, "version": 1, "paths": paths,
			"known_cache": pricingCache})
	case "check":
		summary, err := Discover(ctx, paths)
		if err != nil {
			return err
		}
		return encode.Encode(map[string]any{"checked": true, "format": format, "inventory": summary})
	}
	if *dir == "" {
		return errors.New("export requires --directory")
	}
	manifest, err := Export(ctx, paths, *dir)
	if err != nil {
		return err
	}
	return encode.Encode(map[string]any{"exported": true, "format": format, "version": manifest.Version,
		"files": len(manifest.Files), "inventory": manifest.Inventory})
}
