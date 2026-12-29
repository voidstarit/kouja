package main

import (
	"context"
	"fmt"
	"os"

	"github.com/voidstarit/kouja/internal/state"
)

// state-jet-schema creates a freshly migrated state database so the go-jet
// generator can inspect the current schema.
func main() {
	if len(os.Args) != 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: state-jet-schema <database-path>")
		os.Exit(2)
	}
	store, err := state.Open(context.Background(), os.Args[1])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := store.Close(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
