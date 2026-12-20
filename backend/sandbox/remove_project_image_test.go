package sandbox

import (
	"strings"
	"testing"

	"mike/backend/testutil/sandboxcheck"
)

// A project's built image leaves with its folder; bytes MIKE's build never made are not MIKE's to take.

const retireBaseRef = "docker.io/library/alpine:3.20"

func TestRemoveProjectImageTakesTheProjectsTag(t *testing.T) {
	requireHostImage(t, retireBaseRef)
	sm := newSandboxForTest(t)

	const projectName = "retire-me"
	ref := ProjectImageName(projectName)
	// The fixture carries the label the way the guest's `bud --label` does.
	commitWithLabel(t, retireBaseRef, ref, map[string]string{buildCacheKeyLabel: "a-key-a-build-stamped"})
	t.Cleanup(func() { _, _ = sm.podmanExec("rmi", ref) })

	if err := sm.RemoveProjectImage(projectName); err != nil {
		t.Fatalf("RemoveProjectImage: %v", err)
	}
	out, err := sm.podmanExec("images", "-q", ref)
	if err != nil {
		t.Fatalf("read the name back: %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("the project's image name survived: %s", strings.TrimSpace(string(out)))
	}
}

func TestRemoveProjectImageLeavesAnImageMikesBuildNeverMade(t *testing.T) {
	requireHostImage(t, retireBaseRef)
	sm := newSandboxForTest(t)

	const projectName = "retire-never-mine"
	ref := ProjectImageName(projectName)
	if _, err := sm.podmanExec("tag", retireBaseRef, ref); err != nil {
		t.Fatalf("stage an image under the project's name: %v", err)
	}
	t.Cleanup(func() { _, _ = sm.podmanExec("rmi", ref) })

	if err := sm.RemoveProjectImage(projectName); err != nil {
		t.Fatalf("RemoveProjectImage: %v", err)
	}
	out, err := sm.podmanExec("images", "-q", ref)
	if err != nil {
		t.Fatalf("read the name back: %v", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		t.Errorf("MIKE retired an image its build never made (%s)", ref)
	}
}

func TestRemoveProjectImageOfAnImageNeverBuilt(t *testing.T) {
	sandboxcheck.Require(t, BaseImage)
	sm := newSandboxForTest(t)

	if err := sm.RemoveProjectImage("no-such-project-at-all"); err != nil {
		t.Errorf("retiring an image that was never built = %v, want no error", err)
	}
}
