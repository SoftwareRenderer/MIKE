package api

import (
	"encoding/json/jsontext"
	"net/http"
	"strconv"
	"testing"

	"mike/backend/types"
)

// TestPUTTask_ABodyItCannotApplyIsRejectedWithoutPanicOrSilence: a partial task update the handler cannot
// apply — a wrong-typed field, a value that is not a member of its enum, a body that is not an object at
// all — is a 400, and nothing is written.
func TestPUTTask_ABodyItCannotApplyIsRejectedWithoutPanicOrSilence(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	mux := newTaskMux(h)
	const path = "/api/projects/task-val-proj/tasks/task-val-task"

	// One row per accepted type, so a new field joins a table that already proves the property.
	cases := []struct {
		name string
		body string
		// check reads the field that must not have moved.
		check func(task *types.Task) string
		want  string
	}{
		{"title is a number", `{"title":123}`, func(tk *types.Task) string { return tk.Title }, "validation task"},
		{"prompt is an object", `{"prompt":{"a":1}}`, func(tk *types.Task) string { return tk.Prompt }, ""},
		{"auto_commit is a string", `{"auto_commit":"yes"}`, func(tk *types.Task) string { return boolText(tk.AutoCommit) }, "false"},
		{"auto_merge is a string", `{"auto_merge":"on"}`, func(tk *types.Task) string { return boolText(tk.AutoMerge) }, "false"},
		{"max turns is a string", `{"max_consecutive_failed_turns":"many"}`, func(tk *types.Task) string { return itoa(tk.MaxConsecutiveFailedTurns) }, "0"},
		{"status is a number", `{"status":2}`, func(tk *types.Task) string { return string(tk.Status) }, string(types.StatusBacklog)},
		{"execution_state is a bool", `{"execution_state":true}`, func(tk *types.Task) string { return string(tk.ExecutionState) }, ""},
		{"operating_mode is a number", `{"operating_mode":1}`, func(tk *types.Task) string { return string(tk.OperatingMode) }, ""},
		// The branch fields reach a git command line, so a wrong type must not slip past the
		// ref validator by way of being dropped.
		{"branch is a number", `{"branch":1}`, func(tk *types.Task) string { return tk.Branch }, "main"},
		// Values of the right type but not a valid member are refused the same way: a status
		// no column renders, an execution_state no transition reads, a mode no tool set
		// dispatches on are all worse for the person than a rejected request.
		{"status unknown", `{"status":"parking_lot"}`, func(tk *types.Task) string { return string(tk.Status) }, string(types.StatusBacklog)},
		{"execution_state unknown", `{"execution_state":"napping"}`, func(tk *types.Task) string { return string(tk.ExecutionState) }, ""},
		{"operating_mode unknown", `{"operating_mode":"autocomplete"}`, func(tk *types.Task) string { return string(tk.OperatingMode) }, ""},
		// A body the decoder cannot read at all is refused the same way, never answered with a 200 that
		// applied no fields.
		{"truncated object", `{"title":`, func(tk *types.Task) string { return tk.Title }, "validation task"},
		{"array body", `[]`, func(tk *types.Task) string { return tk.Title }, "validation task"},
		{"string body", `"just a string"`, func(tk *types.Task) string { return tk.Title }, "validation task"},
		{"bare word body", `n`, func(tk *types.Task) string { return tk.Title }, "validation task"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(tc.body))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rr.Code, rr.Body.String())
			}
			task, err := s.Task("task-val-proj", "task-val-task")
			if err != nil {
				t.Fatalf("read stored task: %v", err)
			}
			if got := tc.check(task); got != tc.want {
				t.Errorf("body %s was rejected but still changed the row: field = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestPUTTaskBranchClearsPendingModelName(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	if err := s.SetTaskBranchName("task-val-proj", "task-val-task", "chosen-name"); err != nil {
		t.Fatalf("set pending model name: %v", err)
	}
	if err := s.CreateThread(&types.TaskThread{TaskID: "task-val-task", Name: "Main", GitBranch: "main"}); err != nil {
		t.Fatalf("create Main thread: %v", err)
	}
	if err := s.CreateThread(&types.TaskThread{TaskID: "task-val-task", Name: "Fork", GitBranch: "thread/fork"}); err != nil {
		t.Fatalf("create fork thread: %v", err)
	}
	rr := doTaskRequest(t, newTaskMux(h), http.MethodPut,
		"/api/projects/task-val-proj/tasks/task-val-task", jsontext.Value(`{"branch":"feature/operator"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("branch PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	stored, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read stored task: %v", err)
	}
	if stored.Branch != "feature/operator" || stored.BranchName != "" {
		t.Errorf("stored branch/name = %q/%q, want feature/operator and empty", stored.Branch, stored.BranchName)
	}
	threads, err := s.ThreadsByTask("task-val-task")
	if err != nil {
		t.Fatalf("read threads: %v", err)
	}
	for _, thread := range threads {
		switch thread.Name {
		case "Main":
			if thread.GitBranch != "feature/operator" {
				t.Errorf("Main branch = %q, want feature/operator", thread.GitBranch)
			}
		case "Fork":
			if thread.GitBranch != "thread/fork" {
				t.Errorf("fork branch = %q, want its own thread branch", thread.GitBranch)
			}
		}
	}
}

func TestPUTTask_OnlyATitleEditClearsTheModelsMark(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	mux := newTaskMux(h)
	const path = "/api/projects/task-val-proj/tasks/task-val-task"

	marked, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read seeded task: %v", err)
	}
	marked.TitleLLM = true
	if err := s.UpdateTask(marked); err != nil {
		t.Fatalf("mark the seeded title: %v", err)
	}

	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"prompt":"reworded"}`)); rr.Code != http.StatusOK {
		t.Fatalf("prompt PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	kept, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if !kept.TitleLLM {
		t.Errorf("a PUT that never mentioned the title cleared the model's mark")
	}

	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"title":"retyped by a person"}`)); rr.Code != http.StatusOK {
		t.Fatalf("title PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	retyped, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if retyped.TitleLLM {
		t.Errorf("a person's title kept the model's mark: title=%q", retyped.Title)
	}
}

// TestPUTTask_PartialUpdateLeavesAbsentFieldsAlone pins the half of the contract the pointer
// fields exist for: a field the body does not mention keeps its value,
// and a field the body mentions is written - including the values a naive "is it the zero
// value" check would mistake for absence.
func TestPUTTask_PartialUpdateLeavesAbsentFieldsAlone(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	mux := newTaskMux(h)
	const path = "/api/projects/task-val-proj/tasks/task-val-task"

	// Seed a task where every interesting field is non-zero, so "absent" and "zero" differ.
	seed := `{"title":"seeded","prompt":"seed prompt","output":"seed output","session_id":"sess-1",
		"model_name":"model-a","llama_server_url":"http://example/v1","reasoning_effort":"high",
		"max_consecutive_failed_turns":7,"auto_commit":true,"auto_merge":true,
		"subtasks_auto_merge":true,"title_generating":true,"operating_mode":"plan"}`
	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(seed)); rr.Code != http.StatusOK {
		t.Fatalf("seed PUT: status %d body %s", rr.Code, rr.Body.String())
	}

	// One field written; every other seeded field must survive it.
	rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"title":"renamed"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("rename PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	task, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read stored task: %v", err)
	}
	if task.Title != "renamed" {
		t.Errorf("title = %q, want the value the body sent", task.Title)
	}
	for _, f := range []struct {
		name string
		got  string
		want string
	}{
		{"prompt", task.Prompt, "seed prompt"},
		{"output", task.Output, "seed output"},
		{"session_id", task.SessionID, "sess-1"},
		{"model_name", task.ModelName, "model-a"},
		{"llama_server_url", task.LlamaServerURL, "http://example/v1"},
		{"reasoning_effort", task.ReasoningEffort, "high"},
		{"operating_mode", string(task.OperatingMode), "plan"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q - a field the body never mentioned must not move", f.name, f.got, f.want)
		}
	}
	if task.MaxConsecutiveFailedTurns != 7 || !task.AutoCommit || !task.AutoMerge || !task.SubtasksAutoMerge || !task.TitleGenerating {
		t.Errorf("a numeric or boolean field was reset by a body that never mentioned it: %+v", task)
	}

	// A present false/0/"" is a write, not an omission. These are the rows a plain struct
	// decode cannot express - an omitted field and a false one look identical once decoded -
	// which is the whole reason the fields are pointers.
	clear := `{"max_consecutive_failed_turns":0,"output":"","prompt":""}`
	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(clear)); rr.Code != http.StatusOK {
		t.Fatalf("clear PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	task, err = s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read stored task: %v", err)
	}
	if task.Prompt != "" {
		t.Errorf("prompt = %q, want the explicit empty string the body sent", task.Prompt)
	}
	if task.MaxConsecutiveFailedTurns != 0 {
		t.Errorf("max_consecutive_failed_turns = %d, want the explicit 0 the body sent", task.MaxConsecutiveFailedTurns)
	}
	if task.Output != "" {
		t.Errorf("output = %q, want the explicit empty string the body sent", task.Output)
	}
}

// TestPUTTask_ModeChangeAndPrerequisiteRules holds the two derived behaviours the PUT handler
// owns beyond copying fields: switching operating mode stops a sandbox that is not running so
// the next start remounts with the new mode, and auto_merge implies auto_commit.
func TestPUTTask_ModeChangeAndPrerequisiteRules(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	mux := newTaskMux(h)
	const path = "/api/projects/task-val-proj/tasks/task-val-task"

	// There is no "unset" mode to ask for. Runtime treats an empty mode as act by falling
	// through the tool-set switch, so storing "" would leave a task that behaves like act while
	// every reader sees something else - the client is told instead.
	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"operating_mode":""}`)); rr.Code != http.StatusBadRequest {
		t.Fatalf("empty-mode PUT: status %d body %s, want 400", rr.Code, rr.Body.String())
	}
	// A real mode change lands, and the stored row says so.
	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"operating_mode":"explore"}`)); rr.Code != http.StatusOK {
		t.Fatalf("explore PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	task, err := s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read stored task: %v", err)
	}
	if task.OperatingMode != types.ModeExplore {
		t.Fatalf("operating_mode = %q, want explore", task.OperatingMode)
	}

	// auto_merge without auto_commit: the handler sets auto_commit, because auto-commit is a
	// prerequisite for auto-merge and storing the pair the other way round is a task that
	// silently never merges.
	if rr := doTaskRequest(t, mux, http.MethodPut, path, jsontext.Value(`{"auto_commit":false,"auto_merge":true}`)); rr.Code != http.StatusOK {
		t.Fatalf("auto-merge PUT: status %d body %s", rr.Code, rr.Body.String())
	}
	task, err = s.Task("task-val-proj", "task-val-task")
	if err != nil {
		t.Fatalf("read stored task: %v", err)
	}
	if !task.AutoCommit || !task.AutoMerge {
		t.Errorf("auto_commit=%v auto_merge=%v, want both true after asking for auto-merge", task.AutoCommit, task.AutoMerge)
	}
}

// TestPOSTTask_FieldWrongTypeIsRejected refuses a wrong-typed field on the create path,
// including attachments and operating_mode, the two fields read out of the raw body.
func TestPOSTTask_FieldWrongTypeIsRejected(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	setupTaskValidationProject(t, h, s)
	mux := newTaskMux(h)
	const path = "/api/projects/task-val-proj/tasks"

	for _, tc := range []struct{ name, body string }{
		{"attachments is a number", `{"title":"t","attachments":42}`},
		{"operating_mode unknown", `{"title":"t","operating_mode":"autocomplete"}`},
		{"operating_mode wrong type", `{"title":"t","operating_mode":9}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := doTaskRequest(t, mux, http.MethodPost, path, jsontext.Value(tc.body))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rr.Code, rr.Body.String())
			}
		})
	}
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func itoa(i int) string { return strconv.Itoa(i) }
