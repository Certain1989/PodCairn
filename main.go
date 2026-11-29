package main

import (
	"fmt"
	"github.com/lucasroesler/podstash/pkg/podstash"
	"os"
)

func main() {
	if len(os.Args) > 1 {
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
