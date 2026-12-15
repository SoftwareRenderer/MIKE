package api

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/sandbox"
)

// doSandboxBuildRequest sends a POST request through a mux serving
// HandleSandboxBuild and returns the response recorder.
func doSandboxBuildRequest(t *testing.T, mux *http.ServeMux, projectID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/sandbox/build", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// TestHandleSandboxBuildNoDockerfilePath refuses a build when no Dockerfile path is
// configured. The frontend persists the selected Dockerfile path before it triggers a
// build, so this is the message a person meets when that write did not happen.
func TestHandleSandboxBuildNoDockerfilePath(t *testing.T) {
	h, projID := testProjectHandler(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/{projectID}/sandbox/build", h.HandleSandboxBuild)

	rr := doSandboxBuildRequest(t, mux, projID)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rr.Body.String(), "no Dockerfile path configured for this project") {
		t.Fatalf("body = %q, want error message", rr.Body.String())
	}
}

// The build stream is plain lines with one JSON frame at the end, and the reader can only end its
// wait by recognizing that frame. Both endings are asserted here: a build that succeeded must be
// told by a frame the reader can pick out (flattened, carrying the build's own fields), and a build
// that failed must be told by one `error: ` line with no JSON frame after it — a stream that ends
// without either reads as one that never answered, which is how a person is shown "Build completed
// without result" over an image that exists.
func TestSandboxBuildStreamEndsEitherWithAFrameOrWithAnErrorLine(t *testing.T) {
	for _, tt := range []struct {
		name string
		// outcome is what the sandbox answers the build with.
		outcome func() (*sandbox.BuildResult, error)
		// check reads the stream's last frame.
		check func(*testing.T, string, []string)
	}{
		{
			name: "a build that produced an image",
			outcome: func() (*sandbox.BuildResult, error) {
				return &sandbox.BuildResult{Image: "localhost/mike-test:abc", Commit: "abc", Files: 2}, nil
			},
			check: func(t *testing.T, last string, frames []string) {
				var result map[string]any
				if err := json.Unmarshal([]byte(last), &result); err != nil {
					t.Fatalf("last frame %q is not the JSON result: %v", last, err)
				}
				if status, ok := result["status"].(string); !ok || status == "" {
					t.Fatalf("result frame %q carries no status string for the reader to pick it out by", last)
				}
				// The result is flattened, not nested: the reader's type is the build's own field list.
				if result["image"] != "localhost/mike-test:abc" || result["files"] != float64(2) {
					t.Fatalf("result frame %q does not carry the build's own fields flattened", last)
				}
			},
		},
		{
			name: "a build that failed",
			outcome: func() (*sandbox.BuildResult, error) {
				return nil, errors.New("build docker.io/library/node:22: exit status 125")
			},
			check: func(t *testing.T, last string, frames []string) {
				if !strings.HasPrefix(last, "error: ") {
					t.Fatalf("last frame %q is not the error line the reader is shown", last)
				}
				for _, frame := range frames {
					if strings.HasPrefix(frame, "{") {
						t.Fatalf("a failed build wrote a result frame: %q", frame)
					}
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, projID, s := testProjectHandlerWithStore(t)
			if err := s.UpdateProjectSandboxDockerfilePath(projID, "Dockerfile"); err != nil {
				t.Fatal(err)
			}
			result, buildErr := tt.outcome()
			h.sandboxMgr = &recordingSandbox{result: result, err: buildErr}

			mux := http.NewServeMux()
			mux.HandleFunc("/api/projects/{projectID}/sandbox/build", h.HandleSandboxBuild)
			rr := doSandboxBuildRequest(t, mux, projID)

			frames := sseDataFrames(rr.Body.String())
			if len(frames) == 0 {
				t.Fatalf("stream wrote no frame: %q", rr.Body.String())
			}
			tt.check(t, frames[len(frames)-1], frames)
		})
	}
}
