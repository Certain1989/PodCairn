package main

import (
	"fmt"
	"github.com/lucasroesler/podstash/pkg/podstash"
	"os"
)

func main() {
	initIfEmpty := len(os.Args) == 2 && os.Args[1] == "--init-if-empty"
	if len(os.Args) > 1 && !initIfEmpty {
		cfg := podstash.LoadConfig()
		var offlineErr error
		offline := true
		switch {
		case len(os.Args) == 3 && os.Args[1] == "backup":
			offlineErr = podstash.BackupArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore":
			offlineErr = podstash.RestoreArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore-logical":
			offlineErr = podstash.RestoreLogicalArchive(cfg, os.Args[2])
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
			id, err := podstash.InitializeArchive(podstash.LoadConfig())
			if err == nil {
				fmt.Println(id)
				return
			}
			fmt.Fprintln(os.Stderr, "archive initialization incomplete; state preserved")
			os.Exit(1)
		}
		if len(os.Args) == 2 && os.Args[1] == "configure" {
			if podstash.ConfigureArchive(podstash.LoadConfig()) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "archive settings not confirmed")
			os.Exit(1)
		}
		if os.Args[1] == "manage" && (len(os.Args) == 2 || len(os.Args) == 3 && os.Args[2] == "import") {
			if podstash.RunLocal(podstash.LoadConfig(), len(os.Args) == 3, os.Stdin, os.Stdout) == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "local management incomplete; archive preserved or held")
			os.Exit(1)
		}
		if len(os.Args) == 3 && os.Args[1] == "set-password" && podstash.SetPasswordFile(os.Args[2], os.Stdin) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "password setup failed or invalid command")
		os.Exit(1)
	}
	cfg := podstash.LoadConfig()
	run := podstash.Run
	if initIfEmpty {
		run = podstash.RunWithInitialization
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "podstash startup or shutdown failed")
		os.Exit(1)
	}
}
