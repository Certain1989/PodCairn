package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Certain1989/PodCairn/pkg/podcairn"
)

const usage = `Without a command, PodCairn starts the server.

  podcairn --init-if-empty              start, and set up a new archive in empty folders
  podcairn --version                    show the version
  podcairn init-archive                 set up a new archive
  podcairn set-password FILE            write a password file; the password comes from standard input
  podcairn configure ACTION             read or change saved settings
  podcairn manage [import]              manage podcasts without a browser
  podcairn backup FOLDER                write a full backup
  podcairn restore FOLDER               restore a full backup
  podcairn restore-logical FOLDER       restore a full backup and write its database anew
  podcairn restore-catalogue [--accept-missing] FOLDER
                                        restore a database backup beside the media folder;
                                        with the option also if archived files are missing or changed
  podcairn inventory-report DATABASE MEDIA REPORT
                                        compare a database backup with a media folder`

func main() {
	if len(os.Args) == 5 && os.Args[1] == "inventory-report" {
		e := setInventoryScratch(os.Args[4])
		if e == nil {
			e = podcairn.CompareCatalogueSnapshotInventory(context.Background(), os.Args[2], os.Args[3], os.Args[4])
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, podcairn.InventoryReportDiagnostic(e))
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
		fmt.Fprintln(os.Stderr, "the password file was not written completely, or its name is taken; a file that is there is never replaced")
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
			fmt.Fprintln(os.Stderr, "the folder for temporary data can’t be set")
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
			offlineErr = podcairn.RestoreCatalogueSnapshot(cfg, os.Args[2], false)
		case len(os.Args) == 4 && os.Args[1] == "restore-catalogue" && os.Args[2] == "--accept-missing":
			offlineErr = podcairn.RestoreCatalogueSnapshot(cfg, os.Args[3], true)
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
				fmt.Fprintln(os.Stderr, "the backup is complete and verified, but its report could not be written")
				os.Exit(1)
			}
			fmt.Fprintln(os.Stderr, podcairn.OfflineDiagnostic(offlineErr))
			os.Exit(1)
		}

		if len(os.Args) == 2 && os.Args[1] == "init-archive" {
			id, err := podcairn.InitializeArchive(cfg)
			if err == nil {
				fmt.Println(id)
				return
			}
			fmt.Fprintln(os.Stderr, "the new archive was not set up completely; leave the files as they are")
			os.Exit(1)
		}

		if len(os.Args) == 3 && os.Args[1] == "configure" {
			e := podcairn.RunConfigure(cfg, os.Args[2], os.Stdin, os.Stdout)
			if e == nil {
				return
			}
			fmt.Fprintln(os.Stderr, podcairn.ConfigureDiagnostic(e))
			os.Exit(1)
		}
		if os.Args[1] == "manage" && (len(os.Args) == 2 || len(os.Args) == 3 && os.Args[2] == "import") {
			if podcairn.RunLocal(cfg, len(os.Args) == 3, os.Stdin, os.Stdout) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "the action did not finish; look at the podcast before you repeat it")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "unknown command\n\n"+usage)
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
