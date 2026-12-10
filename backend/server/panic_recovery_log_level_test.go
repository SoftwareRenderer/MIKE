package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/pkg/logging"
)

// TestPanicRecoveryIsVisibleToAWarningLevelLogRead holds the level of the one line that records a
// recovered request panic. The caller of the panicking handler was answered with a 500, so the fault
// reached a person, and this line is the only trace of the cause — at Info an operator reading the log
// at Warn and above never sees that the server panicked at all.
func TestPanicRecoveryIsVisibleToAWarningLevelLogRead(t *testing.T) {
	sink, restore := logging.TestSink()
	defer restore()
	// The read the line has to survive.
	logging.SetLevel("warn")
	defer logging.SetLevel("info")

	const panicValue = "handler exploded"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{id}", func(http.ResponseWriter, *http.Request) {
		panic(panicValue)
	})

	rr := httptest.NewRecorder()
	PanicRecoveryMiddleware(mux).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/projects/amber-quartz", nil))

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("a recovered panic answered %d, want 500", rr.Code)
	}

	out := sink.String()
	if !strings.Contains(out, "component=recovery") || !strings.Contains(out, "level=ERROR") {
		t.Fatalf("no error-level recovery line survived a warning-level read:\n%s", out)
	}
	// The cause is the stack, so the line that carries it is the whole record of the fault.
	for _, want := range []string{"POST /api/projects/{id}", panicValue, "goroutine"} {
		if !strings.Contains(out, want) {
			t.Errorf("the recovery line omits %q:\n%s", want, out)
		}
	}
}
