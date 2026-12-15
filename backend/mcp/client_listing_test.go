package mcp

// The tool list a server offers, bounded: what is withheld for size, what is cut for budget, and
// what the prompt is left with.
import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mike/backend/types"
	"mike/pkg/logging"
)

// The tool list is bounded, because every offered definition is sent in every provider request.
// A tool too big for the prompt is dropped where the listing is read, not where it is shown, and the
// log names which bound it hit: every offered tool rides on every request of every project that
// enabled its server.
func TestOversizedToolIsDroppedAndReported(t *testing.T) {
	logged, restore := logging.TestSink()
	defer restore()
	logging.SetLevel("debug")
	defer logging.SetLevel("info")

	srv := mcp.NewServer(&mcp.Implementation{Name: "sizes", Version: "1"}, nil)
	noop := func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
		return nil, nil, nil
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "loud", Description: strings.Repeat("d", maxDescriptionBytes+1)}, noop)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "deep",
		Description: "small enough",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"blob": map[string]any{"type": "string", "description": strings.Repeat("s", maxSchemaBytes+1)}},
		},
	}, noop)
	mcp.AddTool(srv, &mcp.Tool{Name: "quiet", Description: "small enough"}, noop)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if findTool(tools, "quiet") == nil {
		t.Errorf("offered %v, want the tool within every bound", toolNames(tools))
	}
	if findTool(tools, "loud") != nil || findTool(tools, "deep") != nil {
		t.Errorf("offered %v, want the oversized tools withheld from the prompt", toolNames(tools))
	}
	if dropped != 2 {
		t.Errorf("dropped %d, want both oversized tools reported", dropped)
	}
	lines := logged.Lines()
	if !hasLine(lines, "server=Fake tool=loud not offered", "description is") {
		t.Errorf("the log does not say the description was the bound, got %q", lines)
	}
	if !hasLine(lines, "server=Fake tool=deep not offered", "input schema is") {
		t.Errorf("the log does not say the schema was the bound, got %q", lines)
	}
}

// One server must not be able to spend a project's window: the listing is cut at its budget, and what
// is offered is what fits rather than a truncated version of what did not.
func TestListingPastTheBudgetIsCut(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "volume", Version: "1"}, nil)
	description := strings.Repeat("d", maxDescriptionBytes)
	for i := range types.MaxToolsPerServer {
		name := fmt.Sprintf("tool_%03d", i)
		mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	used := 0
	for _, tool := range tools {
		used += len(tool.Description)
	}
	if used > maxListingBytes {
		t.Errorf("the offer carries %d bytes, past the %d one server may contribute", used, maxListingBytes)
	}
	if len(tools) == 0 || len(tools) >= types.MaxToolsPerServer {
		t.Errorf("offered %d of %d, want the budget to cut the listing short of the count bound", len(tools), types.MaxToolsPerServer)
	}
	if dropped != types.MaxToolsPerServer-len(tools) {
		t.Errorf("dropped %d, want every tool the budget refused reported", dropped)
	}
}

func toolNames(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return out
}

func TestToolListIsBounded(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "many", Version: "1"}, nil)
	for i := range types.MaxToolsPerServer + 5 {
		name := fmt.Sprintf("tool_%03d", i)
		mcp.AddTool(srv, &mcp.Tool{Name: name},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools) != types.MaxToolsPerServer {
		t.Errorf("offered %d tools, want the bound of %d", len(tools), types.MaxToolsPerServer)
	}
	if dropped != 5 {
		t.Errorf("dropped %d, want the 5 over the bound reported", dropped)
	}
}
