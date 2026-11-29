package main

import (
	"fmt"
	"github.com/lucasroesler/podstash/pkg/podstash"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		cfg := podstash.LoadConfig()
		var offlineErr error
		offline := true
		switch {
		case len(os.Args) == 4 && os.Args[1] == "plan-clone":
			var hash string
			hash, offlineErr = podstash.PlanClone(cfg, os.Args[2], os.Args[3])
			if offlineErr == nil {
				fmt.Println(hash)
			}
		case len(os.Args) == 5 && os.Args[1] == "apply-clone":
			offlineErr = podstash.ApplyClone(cfg, os.Args[2], os.Args[3], os.Args[4])
		case len(os.Args) == 3 && os.Args[1] == "backup-legacy":
			offlineErr = podstash.BackupLegacy(cfg, os.Args[2])
		case len(os.Args) == 4 && os.Args[1] == "restore-legacy":
			offlineErr = podstash.RestoreLegacy(os.Args[2], os.Args[3])
		case len(os.Args) == 3 && os.Args[1] == "backup":
			offlineErr = podstash.BackupArchive(cfg, os.Args[2])
		case len(os.Args) == 3 && os.Args[1] == "restore":
			offlineErr = podstash.RestoreArchive(cfg, os.Args[2])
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
		if len(os.Args) == 2 && os.Args[1] == "provision-root" {
			cfg := podstash.LoadConfig()
			id, err := podstash.ProvisionLegacyRoot(cfg.DataDir)
			if err == nil {
				fmt.Println(id)
				return
			}
			fmt.Fprintln(os.Stderr, "legacy root provisioning failed")
			os.Exit(1)
		}
		if len(os.Args) == 3 && os.Args[1] == "set-password" && podstash.SetPasswordFile(os.Args[2], os.Stdin) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "password setup failed or invalid command")
		os.Exit(1)
	}
	cfg := podstash.LoadConfig()
	if err := podstash.Run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "podstash startup or shutdown failed")
		os.Exit(1)
	}
}
