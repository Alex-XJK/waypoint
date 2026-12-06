package main

import (
	"fmt"
	"os"

	"github.com/Alex-XJK/waypoint/pkg/waypoint"
)

func main() {
	// mostly copied from cmd/waypoint/main.go
	if len(os.Args) < 5 {
		fmt.Println("Usage: <backend> <session> <checkpoint-id> <checkpoint-id> [--dir D]")
		os.Exit(1)
	}
	backend := os.Args[1]
	sessionID := os.Args[2]
	ckptIDFirst := os.Args[3]
	ckptIDSecond := os.Args[4]
	targetDir := ""

	for i := 5; i < len(os.Args); i++ {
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
}
