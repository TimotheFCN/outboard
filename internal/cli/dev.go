package cli

import (
	"context"
	"fmt"
	"os"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// initDev prepares a throwaway Mac-side root (OUTBOARD_HOME) with its own
// pueued and lanes. It is a development stand-in for `setup` and never
// touches the production root unless OUTBOARD_HOME points there.
func initDev(args []string) int {
	root, err := mac.Open(mac.DefaultRootDir())
	if err == nil {
		err = root.WritePueueConfig()
	}
	ctx := context.Background()
	if err == nil {
		err = root.StartPueuedDev(ctx)
	}
	if err == nil {
		err = root.EnsureLanes(ctx, proto.DefaultLaneCapacity)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "outboard mac init-dev:", err)
		return 1
	}
	fmt.Println(root.Dir)
	return 0
}
