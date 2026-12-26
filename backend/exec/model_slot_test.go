package exec

import (
	"fmt"
	"testing"
)

func TestModelConfig_SetAndGet(t *testing.T) {
	t.Parallel()
	mc := &modelConfig{
		serverURL: "http://old-server/v1",
		modelName: "old-model",
	}

	url, model := mc.get()
	if url != "http://old-server/v1" {
		t.Errorf("expected initial URL 'http://old-server/v1', got %q", url)
	}
	if model != "old-model" {
		t.Errorf("expected initial model 'old-model', got %q", model)
	}

	mc.set("http://new-server/v1", "new-model")

	url, model = mc.get()
	if url != "http://new-server/v1" {
		t.Errorf("expected URL 'http://new-server/v1', got %q", url)
	}
	if model != "new-model" {
		t.Errorf("expected model 'new-model', got %q", model)
	}
}

func TestOutputBudgetUsesTheSameReserveAsThePromptCeiling(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)
	const window = 1000
	providers := fmt.Sprintf(`[{"id":1,"kind":"llm","url":"http://provider","models":[{"name":"test-model","context_window":%d}]}]`, window)
	if err := te.store.SetConfigValue("providers", providers); err != nil {
		t.Fatalf("seed provider: %v", err)
	}

	got := outputBudget(te.configStore, "test-model", "http://provider")
	want := promptReserve(window, defaultSummarizeThreshold)
	if got != want {
		t.Errorf("outputBudget() = %d, want the prompt reserve %d", got, want)
	}
}

func TestModelConfig_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	mc := &modelConfig{
		serverURL: "http://initial/v1",
		modelName: "initial-model",
	}

	done := make(chan bool, 2)

	go func() {
		for i := range 100 {
			mc.set("http://server/v1", fmt.Sprintf("model-%d", i))
		}
		done <- true
	}()

	go func() {
		for range 100 {
			_, _ = mc.get()
		}
		done <- true
	}()

	<-done
	<-done

	// The race detector is the assertion: a plain run reaches this line either way.
	_, _ = mc.get()
}
