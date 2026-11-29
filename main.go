package main

import (
	"fmt"
	"github.com/lucasroesler/podstash/pkg/podstash"
	"os"
)

func main() {
	if len(os.Args) > 1 {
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
