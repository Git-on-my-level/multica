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

// Clients from v0.18.0 on show the new Projects only when a workspace says
// new_project=true, so the key must stay on whatever the flags say, and must
// not turn multica_v1 on with it (MUL-12655).
func TestNewProjectIsAlwaysPublished(t *testing.T) {
	staticV1 := func(on bool) *featureflag.Service {
		provider := featureflag.NewStaticProvider()
		provider.Set(MulticaV1, featureflag.Rule{Default: on})
		provider.Set("new_project", featureflag.Rule{Default: false})
		return featureflag.NewService(provider)
	}
	t.Setenv("FF_NEW_PROJECT", "false")
	t.Setenv("FF_MULTICA_V1", "false")

	for _, tc := range []struct {
		name   string
		flags  *featureflag.Service
		wantV1 bool
	}{
		{name: "no flag service", flags: nil},
		{name: "FF_NEW_PROJECT=false", flags: featureflag.NewService(featureflag.NewEnvProvider(featureflag.EnvOverridePrefix))},
		{name: "rule off", flags: staticV1(false)},
		{name: "rule off, multica_v1 on", flags: staticV1(true), wantV1: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateWorkspaceFlags(context.Background(), tc.flags)
			if on, published := got["new_project"]; !published || !on {
				t.Fatalf("workspace flags = %+v, want new_project=true", got)
			}
			if got[MulticaV1] != tc.wantV1 {
				t.Fatalf("workspace flags = %+v, want multica_v1=%v", got, tc.wantV1)
			}
		})
	}
}

func TestMinimalRuntimeBriefEnvOverride(t *testing.T) {
	svc := featureflag.NewService(featureflag.NewEnvProvider(featureflag.EnvOverridePrefix))
	if MinimalRuntimeBriefEnabled(context.Background(), svc) {
		t.Fatal("expected minimal_runtime_brief off by default")
	}
	if MinimalRuntimeBriefEnabled(context.Background(), nil) {
		t.Fatal("expected minimal_runtime_brief off without a flag service")
	}

	t.Setenv("FF_MINIMAL_RUNTIME_BRIEF", "true")
	if !MinimalRuntimeBriefEnabled(context.Background(), svc) {
		t.Fatal("expected FF_MINIMAL_RUNTIME_BRIEF=true to enable minimal_runtime_brief")
	}
	if !EvaluateFrontendPublicFlags(context.Background(), svc)[MinimalRuntimeBrief] {
		t.Fatal("expected minimal_runtime_brief published to clients once enabled")
	}
}
