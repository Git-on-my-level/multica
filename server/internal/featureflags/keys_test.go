package featureflags

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/pkg/featureflag"
)

func TestResourceLabelsCompatDecisionStaysEnabled(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	if !flags[resourceLabelsCompat] {
		t.Fatal("resource labels must stay enabled for installed clients")
	}
}

// MUL-5345: hang stack capture is gone from this build, but v0.4.13–v0.4.18 are
// installed and still hold a debugger channel open on every renderer whenever
// this key arrives as `true`. Those clients are fail-closed on absence, so NOT
// publishing the key is what disarms them — re-adding it would put a flag flip
// back within reach of a fleet that can no longer produce a usable stack.
func TestDesktopHangStackCaptureIsNotPublished(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	if _, published := flags["desktop_hang_stack_capture"]; published {
		t.Fatal("hang stack capture must stay unpublished so installed clients keep their debugger channels closed")
	}
}

func TestAgentBuilderCompatDecisionStaysEnabled(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	if !flags[agentBuilderCompat] {
		t.Fatal("agent builder must stay enabled for installed clients")
	}
}

func TestAgentSkillTogglesCompatDecisionStaysEnabled(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	if !flags[agentSkillTogglesCompat] {
		t.Fatal("agent skill toggles must stay enabled for installed v0.4.0 clients")
	}
}

func TestPluginsV1DefaultsOff(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	if flags[PluginsV1] {
		t.Fatal("plugins_v1 must stay disabled unless explicitly enabled")
	}
}

func TestPluginSubFlagsAreNotPublished(t *testing.T) {
	flags := EvaluateFrontendPublicFlags(context.Background(), nil)
	for _, retired := range []string{"private_plugins_v1", "remote_mcp_plugins_v1"} {
		if _, published := flags[retired]; published {
			t.Fatalf("retired Plugin sub-flag %q must not be published", retired)
		}
	}
}

func TestMulticaV1WorkspaceTargeting(t *testing.T) {
	provider := featureflag.NewStaticProvider()
	provider.Set(MulticaV1, featureflag.Rule{
		Default: false,
		AllowBy: "workspace_id",
		Allow:   []string{"ws-dogfood"},
	})
	svc := featureflag.NewService(provider)

	dogfoodCtx := featureflag.WithEvalContext(context.Background(), featureflag.EvalContext{
		WorkspaceID: "ws-dogfood",
	})
	externalCtx := featureflag.WithEvalContext(context.Background(), featureflag.EvalContext{
		WorkspaceID: "ws-external",
	})

	if !MulticaV1Enabled(dogfoodCtx, svc) {
		t.Fatal("expected multica_v1 enabled for allowlisted workspace")
	}
	if MulticaV1Enabled(externalCtx, svc) {
		t.Fatal("expected multica_v1 disabled for non-allowlisted workspace")
	}
	if MulticaV1Enabled(context.Background(), svc) {
		t.Fatal("expected multica_v1 disabled when eval context is absent")
	}

	dogfoodFlags := EvaluateWorkspaceFlags(dogfoodCtx, svc)
	if !dogfoodFlags[MulticaV1] {
		t.Fatalf("EvaluateWorkspaceFlags(dogfood) = %+v, want true", dogfoodFlags)
	}
	externalFlags := EvaluateWorkspaceFlags(externalCtx, svc)
	if externalFlags[MulticaV1] {
		t.Fatalf("EvaluateWorkspaceFlags(external) = %+v, want false", externalFlags)
	}
}

func TestMulticaV1EnvOverride(t *testing.T) {
	t.Setenv("FF_MULTICA_V1", "true")
	svc := featureflag.NewService(featureflag.NewEnvProvider(featureflag.EnvOverridePrefix))
	if !MulticaV1Enabled(context.Background(), svc) {
		t.Fatal("expected FF_MULTICA_V1=true to enable multica_v1")
	}
}
