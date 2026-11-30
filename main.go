package main

import (
	"fmt"
	"github.com/Certain1989/PodCairn/pkg/podcairn"
	"os"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("PodCairn " + podcairn.Version())
		return
	}
	initIfEmpty := len(os.Args) == 2 && os.Args[1] == "--init-if-empty"
	if len(os.Args) > 1 && !initIfEmpty {
		cfg := podcairn.LoadConfig()
		var offlineErr error
		offline := true
		switch {
		case len(os.Args) == 3 && os.Args[1] == "backup":
			offlineErr = podcairn.BackupArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore":
			offlineErr = podcairn.RestoreArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore-logical":
			offlineErr = podcairn.RestoreLogicalArchive(cfg, os.Args[2])
		default:
			offline = false
		}
		if offline {
			if offlineErr == nil {
				return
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
		if len(os.Args) == 3 && os.Args[1] == "upgrade-catalogue" && os.Args[2] == "--confirmed-backup" {
			if podcairn.UpgradeCatalogue(cfg) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "catalogue upgrade incomplete; preserve archive and verify backup")
			os.Exit(1)
		}
		if len(os.Args) == 2 && os.Args[1] == "configure" {
			if podcairn.ConfigureArchive(cfg) == nil {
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
		if len(os.Args) == 3 && os.Args[1] == "set-password" && podcairn.SetPasswordFile(os.Args[2], os.Stdin) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "password setup failed or invalid command")
		os.Exit(1)
	}
	cfg := podcairn.LoadConfig()
	run := podcairn.Run
	if initIfEmpty {
		run = podcairn.RunWithInitialization
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, podcairn.StartupDiagnostic(err))
		os.Exit(1)
	}
}
