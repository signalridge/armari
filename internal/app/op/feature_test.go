package op

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/platform/errs"
)

func TestInvokeEnforcesFeatureAndBuildCapability(t *testing.T) {
	var on atomic.Bool
	r := NewRegistry()
	if err := r.RegisterFeature(FeatureFlag{Name: "nofn", Owner: "t", RemovalCondition: "x"}); err == nil {
		t.Fatal("RegisterFeature without Enabled must fail")
	}
	if err := r.RegisterFeature(FeatureFlag{
		Name: "gated", Owner: "t", RemovalCondition: "x",
		Enabled:       on.Load,
		RequiresBuild: []BuildCapability{"host-x"},
	}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	reg := func(name, feature string) {
		t.Helper()
		err := Register(r, Spec{
			Name: name, Surfaces: allOnSurfaces(), MCPTool: "t_" + name[:1], Effect: EffectRead, Feature: feature,
		}, func(context.Context, Caller, sampleIn) (sampleOut, error) {
			calls.Add(1)
			return sampleOut{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reg("paper.get", "gated")
	reg("tag.list", "")

	caller := Caller{Transport: TransportDesktop, Locality: LocalityLocal, Scopes: NewScopes(ScopeRead)}
	invoke := func(name string) error {
		_, err := r.Invoke(context.Background(), caller, name, []byte(`{}`))
		return err
	}
	denied := func(err error) {
		t.Helper()
		if err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
			t.Fatalf("got %v, want policyDenied", err)
		}
	}

	denied(invoke("paper.get")) // flag off
	on.Store(true)
	denied(invoke("paper.get")) // flag on, build capability missing
	if calls.Load() != 0 {
		t.Fatalf("handler ran %d times while gated", calls.Load())
	}
	r.SetBuildCapabilities("host-x")
	if err := invoke("paper.get"); err != nil {
		t.Fatalf("enabled feature: %v", err)
	}
	on.Store(false)
	denied(invoke("paper.get"))
	if err := invoke("tag.list"); err != nil { // no declared feature: never gated
		t.Fatalf("ungated op: %v", err)
	}
}
