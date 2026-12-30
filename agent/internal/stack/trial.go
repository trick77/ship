//go:build shiptrial

package stack

import (
	"cmp"
	"os"
)

// A trial build takes own images from a local registry. Never in the shipped binary.
func init() { registry = cmp.Or(os.Getenv("SHIP_TRIAL_REGISTRY"), registry) }
