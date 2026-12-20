package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/api"
	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/registry"
)

// runBackupCommand writes a hub archive without starting the hub:
//
//	doimus backup                    write to doimus-backup-YYYYMMDD.doimus
//	doimus backup <path.doimus>      write to given path
//	doimus backup -                  write to stdout (for redirection)
//
// It opens the database read-only for a consistent snapshot (VACUUM INTO), so it
// is safe to run against a live hub. By default the archive omits the server
// secrets (safe mode). Use --migration to include them so the archive can be
// restored on a different hub; migration archives must be passphrase-protected.
func runBackupCommand(args []string) error {
	mode := "safe"
	passphrase := ""
	var target string
	for _, a := range args {
		switch {
		case a == "--migration":
			mode = "migration"
		case strings.HasPrefix(a, "--passphrase="):
			passphrase = strings.TrimPrefix(a, "--passphrase=")
		case a == "--passphrase":
			// not supported inline; ignore
		case target == "":
			target = a // first non-flag arg is the output path
		}
	}
	if mode == "migration" && passphrase == "" {
		return fmt.Errorf("migration mode requires --passphrase")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	out := os.Stdout
	var writePath string
	if target == "" {
		writePath = fmt.Sprintf("doimus-backup-%s.doimus", time.Now().Format("20060102"))
		target = writePath
	}
	if target != "-" {
		f, err := os.Create(target)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}

	store, err := registry.NewStore(cfg.Storage.Path, cfg.Server.Secret)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer store.Close()

	pluginDataDir := filepath.Join(config.DataDirectory(), "plugin-data")
	if err := backup.Write(out, cfg.Storage.Path, config.ConfigFilePath(), api.Version, store.Backup, mode, passphrase, cfg.Plugins.InstallDir, pluginDataDir); err != nil {
		return err
	}
	if writePath != "" {
		fmt.Printf("Wrote %s (%s)\n", writePath, mode)
	}
	return nil
}

// runRestoreCommand applies a hub archive without starting the hub, for
// recovering a hub whose data is unusable. Run it with the hub stopped; it
// writes a safety copy of the current data first.
//
//	doimus restore <archive.doimus> [--passphrase=SECRET]
//
// The passphrase may also come from DOIMUS_BACKUP_PASSPHRASE or, when the flag
// is given as a bare --passphrase, stdin. A secret on the command line is
// visible in the process list and the shell history, so the env/stdin forms are
// preferred; the flag stays for compatibility.
func runRestoreCommand(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: doimus restore <archive.doimus> [--passphrase=SECRET]")
	}
	target := args[0]
	rest := args[1:]

	passphrase := os.Getenv("DOIMUS_BACKUP_PASSPHRASE")
	readStdin := false
	for _, a := range rest {
		if strings.HasPrefix(a, "--passphrase=") {
			passphrase = strings.TrimPrefix(a, "--passphrase=")
		}
		if a == "--passphrase" {
			readStdin = true
		}
	}
	if readStdin {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read passphrase from stdin: %w", err)
		}
		passphrase = strings.TrimRight(line, "\r\n")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	f, err := os.Open(target)
	if err != nil {
		return err
	}
	defer f.Close()

	pluginDataDir := filepath.Join(config.DataDirectory(), "plugin-data")
	safety, err := backup.Restore(f, cfg.Storage.Path, config.ConfigFilePath(), passphrase, cfg.Plugins.InstallDir, pluginDataDir)
	if err != nil {
		return err
	}

	fmt.Printf("Restored from %s\n", target)
	if safety != "" {
		fmt.Printf("Previous data saved to %s\n", safety)
	}
	fmt.Println("Restart the hub to apply the restored data.")
	return nil
}
