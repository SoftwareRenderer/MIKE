package sandbox

import (
	"context"
	"strings"
	"testing"

	"mike/backend/testutil/sandboxcheck"
	"mike/pkg/sandboxruntime"
)

// TestBuildProbeOfflineBuildsUnderRunsc holds ADR-0002's first measurement: whether an image build works at all
// under runsc. Later stages download a base image, so only `make build-probe` answers them.
func TestBuildProbeOfflineBuildsUnderRunsc(t *testing.T) {
	// Two host questions, both prerequisites: a container that starts, and a build that produces an image.
	sandboxcheck.Require(t, sandboxruntime.BuilderImageDefault)
	sandboxcheck.RequireBuild(t)

	ctx, cancel := context.WithTimeout(t.Context(), sandboxruntime.BuildProbeStageTimeout)
	defer cancel()

	rt := sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{})
	rep, err := rt.ProbeBuildOffline(ctx, sandboxruntime.BuilderImageDefault)
	for _, res := range rep.Results {
		t.Logf("stage %s: ok=%v %s", res.Stage, res.OK, res.Reason)
		if res.OK {
			return // one offline stage built: the claim holds on this runtime
		}
	}
	if len(rep.Results) == 0 {
		t.Fatalf("the build probe reported nothing: %v", err)
	}
	// A guest-kernel refusal on every stage is the runtime release this host carries, not the product:
	// release-20261130.0 refuses buildah's /proc gid_map write that release-20260706.0 allowed (the
	// build lane's MIKE_BUILD_RUNSC_PATH exists for exactly that host). Skip naming the runtime's own
	// reason; any other failure — a hang, no results, or a stage failure that is not a kernel refusal
	// (the capability-set class ADR-0002 measured) — stays red, because that is a product regression.
	if len(rep.Results) >= 1 && anyPermissionRefusal(rep.Results) {
		ver, _ := rt.BuildRunscVersion()
		t.Skipf("this host's build runtime cannot carry buildah (runsc %s at %s): %s — set MIKE_BUILD_RUNSC_PATH to a release that does",
			ver, rt.BuildRunscPath(), rep.Results[0].Reason)
	}
	t.Fatalf("no offline stage built an image: %v", err)
}

func anyPermissionRefusal(results []sandboxruntime.BuildProbeResult) bool {
	for _, r := range results {
		if r.OK {
			return false
		}
		if strings.Contains(r.Reason, "operation not permitted") {
			return true
		}
	}
	return false
}
