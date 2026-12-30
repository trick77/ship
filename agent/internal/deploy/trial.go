//go:build shiptrial

package deploy

import (
	"cmp"
	"context"
	"os"
)

// A trial build runs a managed deploy end to end without keyless signing: images pushed to a local registry carry no
// signature. Never in the shipped binary.
func init() {
	sourcePrefix = cmp.Or(os.Getenv("SHIP_TRIAL_SOURCE"), sourcePrefix)
	verifySignature = func(r *Runner, _ context.Context, _ *Deploy, out *tail, _ string, s signed) error {
		r.o.Log.Warn("TRIAL BUILD: signature not verified", "image", s.ref())
		out.write("TRIAL BUILD: signature not verified\n")
		return nil
	}
}
