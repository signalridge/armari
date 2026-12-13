package ops_test

import (
	"context"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
)

// TestRegisteredFeatureRequirementsAreEnforcedByInvoke walks every registered
// op: one that declares a Feature must name a registered flag with an Enabled
// func, and while the flag is off Invoke refuses it before the handler (the
// contract registry has no dependencies, so any handler call would fail
// differently) on every transport (M-A-24).
func TestRegisteredFeatureRequirementsAreEnforcedByInvoke(t *testing.T) {
	t.Setenv(ops.EnvFeatureRemoteSync, "")
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]op.FeatureFlag{}
	for _, f := range reg.Features() {
		if f.Enabled == nil {
			t.Fatalf("feature %q has no Enabled func", f.Name)
		}
		flags[f.Name] = f
	}
	gated := 0
	for _, o := range reg.List() {
		if o.Spec.Feature == "" {
			continue
		}
		gated++
		f, ok := flags[o.Spec.Feature]
		if !ok {
			t.Fatalf("op %s declares unregistered feature %q", o.Spec.Name, o.Spec.Feature)
		}
		if f.Enabled() {
			t.Fatalf("feature %q unexpectedly enabled", f.Name)
		}
		for _, tr := range []op.Transport{op.TransportDesktop, op.TransportCLI, op.TransportMCPStdio, op.TransportMCPHTTP, op.TransportHTTP} {
			caller := op.Caller{Transport: tr, Locality: op.LocalityLocal, Scopes: op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeOnline, op.ScopeWrite)}
			_, err := reg.Invoke(context.Background(), caller, o.Spec.Name, []byte(`{}`))
			e := errs.FromError(err)
			if err == nil || e.Code != errs.CodePolicyDenied || !strings.Contains(e.Message, f.Name+" feature is disabled") {
				t.Fatalf("%s on %s with %s off: got %v", o.Spec.Name, tr, f.Name, err)
			}
		}
	}
	if gated == 0 {
		t.Fatal("expected at least one feature-gated op (remote_sync)")
	}
}
