package main

import (
	"fmt"
	"os"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/recovery"
)

func main() {
	if err := recovery.Run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
