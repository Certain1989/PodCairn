package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Certain1989/PodCairn/pkg/podcairn"
)

func main() {
	if len(os.Args) == 5 && os.Args[1] == "inventory-report" {
		if setInventoryScratch(os.Args[4]) != nil || podcairn.CompareCatalogueSnapshotInventory(context.Background(), os.Args[2], os.Args[3], os.Args[4]) != nil {
			fmt.Fprintln(os.Stderr, "inventory report unavailable or incomplete")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("PodCairn " + podcairn.Version())
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "set-password" {
		if podcairn.SetPasswordFile(os.Args[2], os.Stdin) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "password setup failed")
		os.Exit(1)
	}
	var cfg podcairn.Config
	if len(os.Args) == 3 && os.Args[1] == "configure" {
		cfg = podcairn.LoadStoppedConfig()
	} else {
		cfg = podcairn.LoadConfig()
	}
	// SQLite scratch indexes are anonymous files. The private config mount is
	// the default writable filesystem in the read-only container.
	if os.Getenv("SQLITE_TMPDIR") == "" {
		if err := os.Setenv("SQLITE_TMPDIR", cfg.ConfigDir); err != nil {
			fmt.Fprintln(os.Stderr, "cannot configure scratch storage")
			os.Exit(1)
		}
	}
	initIfEmpty := len(os.Args) == 2 && os.Args[1] == "--init-if-empty"
	if len(os.Args) > 1 && !initIfEmpty {
		var offlineErr error
		var backupCopyComplete bool
		offline := true
		switch {
		case len(os.Args) == 3 && os.Args[1] == "backup":
			backupCopyComplete, offlineErr = podcairn.BackupArchiveWithResult(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore":
			offlineErr = podcairn.RestoreArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore-catalogue":
			offlineErr = podcairn.RestoreCatalogueSnapshot(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore-logical":
			offlineErr = podcairn.RestoreLogicalArchive(cfg, os.Args[2])
		case len(os.Args) == 4 && (os.Args[1] == "restore" || os.Args[1] == "restore-logical") && os.Args[2] == "--reuse-local-settings":
			offlineErr = podcairn.RestoreArchiveReuseLocalSettings(cfg, os.Args[3], os.Args[1] == "restore-logical")
		case len(os.Args) == 4 && (os.Args[1] == "restore" || os.Args[1] == "restore-logical") && os.Args[2] == "--remap":
			offlineErr = podcairn.RestoreArchiveRemapped(cfg, os.Args[3], os.Args[1] == "restore-logical")
		default:
			offline = false
		}
		if offline {
			if offlineErr == nil {
				return
			}
			if backupCopyComplete {
				fmt.Fprintln(os.Stderr, "full backup copy verified; private health report unavailable")
				os.Exit(1)
			}
			fmt.Fprintln(os.Stderr, "offline operation failed; preserve all partial state")
			os.Exit(1)
		}

		if len(os.Args) == 2 && os.Args[1] == "init-archive" {
			id, err := podcairn.InitializeArchive(cfg)
			if err == nil {
				fmt.Println(id)
				return
			}
			fmt.Fprintln(os.Stderr, "archive initialization incomplete; state preserved")
			os.Exit(1)
		}

		if len(os.Args) == 3 && os.Args[1] == "configure" {
			if podcairn.RunConfigure(cfg, os.Args[2], os.Stdin, os.Stdout) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "archive settings not confirmed")
			os.Exit(1)
		}
		if os.Args[1] == "manage" && (len(os.Args) == 2 || len(os.Args) == 3 && os.Args[2] == "import") {
			if podcairn.RunLocal(cfg, len(os.Args) == 3, os.Stdin, os.Stdout) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "local management incomplete; archive preserved or held")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "password setup failed or invalid command")
		os.Exit(1)
	}
	run := podcairn.Run
	if initIfEmpty {
		run = podcairn.RunWithInitialization
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, podcairn.StartupDiagnostic(err))
		os.Exit(1)
	}
}

// setInventoryScratch keeps an explicit SQLITE_TMPDIR. Otherwise the
// disposable, anonymous SQLite indexes use the report's private writable
// directory: the read-only scratch container has no /tmp.
func setInventoryScratch(output string) error {
	if os.Getenv("SQLITE_TMPDIR") != "" || !filepath.IsAbs(output) {
		return nil
	}
	return os.Setenv("SQLITE_TMPDIR", filepath.Dir(output))
}
