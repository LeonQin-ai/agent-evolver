package main

import (
	"log"
	"os"

	"agent-evolver/internal/controlplane"
)

func main() {
	if err := controlplane.Run(os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}
