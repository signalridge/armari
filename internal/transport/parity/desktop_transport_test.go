package parity_test

import (
	"context"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/desktop"
)

func (h *parityHarness) invokeDesktop(ctx context.Context, opName, inputJSON string) transportOutcome {
	outStr, err := desktop.InvokeWithCaller(ctx, h.profileFor(op.TransportDesktop), opName, inputJSON)
	if err != nil {
		e := errs.FromError(err)
		return transportOutcome{
			surface: "desktop",
			errCode: e.Code,
		}
	}
	return transportOutcome{
		surface:  "desktop",
		ok:       true,
		bodyJSON: canonicalJSON(h.t, []byte(outStr)),
	}
}
