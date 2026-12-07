package main

import (
	"fmt"
	"os"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

func main() {
	// mostly copied from cmd/waypoint/main.go
	if len(os.Args) == 6 && os.Args[1] == "blame" {
		mode := os.Args[2]
		sessionID := os.Args[3]
		ckptID := os.Args[4]
		path := os.Args[5]
		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		if mode == "normal" {
			if err := manager.BenchGitLog(ckptID, path); err != nil {
				fmt.Printf("Error on blame: %v\n", err)
				os.Exit(1)
			}
		} else if mode == "fast" {
			if err := manager.BenchGitLogFast(ckptID, path); err != nil {
				fmt.Printf("Error on blame: %v\n", err)
				os.Exit(1)
			}
		} else {
			fmt.Fprintf(os.Stderr, "Error: unknown blame mode %q (want normal or fast)\n", mode)
			os.Exit(1)
		}
	} else if len(os.Args) >= 6 && os.Args[1] == "diff" {
		backend := os.Args[2]
		sessionID := os.Args[3]
		ckptIDFirst := os.Args[4]
		ckptIDSecond := os.Args[5]
		targetDir := ""

		for i := 6; i < len(os.Args); i++ {
			switch os.Args[i] {
			case "--dir":
				if i+1 >= len(os.Args) {
					fmt.Println("Error: --dir requires a value")
					os.Exit(1)
				}
				targetDir = os.Args[i+1]
				i++
			default:
				fmt.Printf("Error: unknown flag: %s\n", os.Args[i])
				os.Exit(1)
			}
		}

		manager, err := waypoint.LoadManager(sessionID)
		if err != nil {
			fmt.Printf("Error loading session: %v\n", err)
			os.Exit(1)
		}
		if err := manager.BenchDiffBaselines(ckptIDFirst, ckptIDSecond, targetDir, backend); err != nil {
			fmt.Printf("Error on diff: %v\n", err)
			os.Exit(1)
		}
	} else {
		fmt.Println("Usage: diff <backend> <session> <checkpoint-id> <checkpoint-id> [--dir D]")
		fmt.Println("Usage: blame <mode> <session> <checkpoint-id> <target>, mode is normal or fast")
		os.Exit(1)
	}
}