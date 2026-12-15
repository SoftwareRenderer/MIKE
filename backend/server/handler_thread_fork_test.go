package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"mike/backend/testutil/testgit"
)

// TestThreadForkActivatesTheThreadAndSwitchGivesItBack makes a fork the active thread of the task, answers
// the row the client will draw, and is named by counting the forks when no edited question came with it. A
// switch moves the pointer of the task back. Exactly one thread is ever active: a second one leaves the
// picker showing two conversations as current.
func TestThreadForkActivatesTheThreadAndSwitchGivesItBack(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")
	taskPath := "/api/projects/" + projID + "/tasks/" + taskID

	mainThreadID := mustJSON[[]map[string]any](t, testResponseAuth(t, s,
		testRequest(http.MethodGet, taskPath+"/threads", nil)).Body)[0]["id"].(string)

	forkedFrom := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest(http.MethodPost,
		taskPath+"/messages", map[string]any{"role": "user", "content": "Message to fork from"})).Body)

	rr := testResponseAuth(t, s, testRequest(http.MethodPost, taskPath+"/threads/fork",
		map[string]any{"from_thread_id": mainThreadID, "from_message_id": forkedFrom["id"].(string)}))
	if rr.Code != http.StatusCreated {
		t.Fatalf("fork: expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	fork := mustJSON[map[string]any](t, rr.Body)
	forkThreadID, _ := fork["id"].(string)
	if fork["task_id"] != taskID {
		t.Errorf("the fork answered task_id %v, want %s", fork["task_id"], taskID)
	}
	if fork["is_active"] != true {
		t.Errorf("the fork answered is_active %v, want true — the response is what the tab opens on", fork["is_active"])
	}
	if name, _ := fork["name"].(string); name != "Fork #2" {
		t.Errorf("a fork with no edited question is named %q, want the fork count", name)
	}

	if got, _ := getTaskField(t, s, projID, taskID, "current_thread_id").(string); got != forkThreadID {
		t.Errorf("current_thread_id = %s after the fork, want %s", got, forkThreadID)
	}
	if got := onlyActiveThread(t, s, projID, taskID); got != forkThreadID {
		t.Errorf("the active thread is %s after the fork, want %s", got, forkThreadID)
	}

	rr = testResponseAuth(t, s, testRequest(http.MethodPost, taskPath+"/threads/switch",
		map[string]any{"thread_id": mainThreadID}))
	if rr.Code != http.StatusOK {
		t.Fatalf("switch to Main: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if got, _ := getTaskField(t, s, projID, taskID, "current_thread_id").(string); got != mainThreadID {
		t.Errorf("current_thread_id = %s after the switch, want %s", got, mainThreadID)
	}
	if got := onlyActiveThread(t, s, projID, taskID); got != mainThreadID {
		t.Errorf("the active thread is %s after the switch, want %s", got, mainThreadID)
	}
}

// TestThreadForkFromInactiveThread forks from a thread that is not active without corrupting the worktree
// stash hash that thread saved. A fork stashes the current worktree, so saving that stash under the
// inactive thread would replace the stash of that thread with the state of the wrong worktree.
func TestThreadForkFromInactiveThread(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	initialContent := "hello world\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "file.txt"), []byte(initialContent), 0o644); err != nil {
		t.Fatalf("write initial file: %v", err)
	}
	initGitRepo(t, tmpDir)
	// file.txt is committed so git tracks it: `clean -fd` discards an untracked file.
	testgit.Git(t, tmpDir, "add", "file.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "Add file.txt")

	projID := createProjectRow(t, s, "fork-inactive-test", tmpDir)

	taskID := createTestTask(t, s, projID, "test task")

	worktreePath := startTaskWorktree(t, s, projID, taskID)

	// Thread A (Main) writes "hello friend".
	friendContent := "hello friend\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "file.txt"), []byte(friendContent), 0o644); err != nil {
		t.Fatalf("write friend content: %v", err)
	}

	listReq := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)
	listRR := testResponseAuth(t, s, listReq)
	threads := mustJSON[[]map[string]any](t, listRR.Body)
	mainThreadID := threads[0]["id"].(string)

	// Two checkpoint messages on Main give the two fork points.
	msgReq1 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Message 1",
	})
	msgRR1 := testResponseAuth(t, s, msgReq1)
	msg1Data := mustJSON[map[string]any](t, msgRR1.Body)
	msg1ID := msg1Data["id"].(string)

	msgReq2 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Message 2",
	})
	msgRR2 := testResponseAuth(t, s, msgReq2)
	msg2Data := mustJSON[map[string]any](t, msgRR2.Body)
	msg2ID := msg2Data["id"].(string)

	// Thread B forks from Message 1.
	forkReq1 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msg1ID,
	})
	forkRR1 := testResponseAuth(t, s, forkReq1)
	if forkRR1.Code != http.StatusCreated {
		t.Fatalf("fork B: %d %s", forkRR1.Code, forkRR1.Body.String())
	}
	fork1Data := mustJSON[map[string]any](t, forkRR1.Body)
	forkBID := fork1Data["id"].(string)

	// Thread B writes "hello choom".
	choomContent := "hello choom\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "file.txt"), []byte(choomContent), 0o644); err != nil {
		t.Fatalf("write choom content: %v", err)
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", choomContent, "on fork B")

	// Thread C forks from Message 2 on Main while the worktree stands on B. A fork does not rewrite the
	// stash hash of Main.
	forkReq2 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msg2ID,
	})
	forkRR2 := testResponseAuth(t, s, forkReq2)
	if forkRR2.Code != http.StatusCreated {
		t.Fatalf("fork C: %d %s", forkRR2.Code, forkRR2.Body.String())
	}
	fork2Data := mustJSON[map[string]any](t, forkRR2.Body)
	forkCID := fork2Data["id"].(string)

	// A switch to Main shows "hello friend".
	switchReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	})
	switchRR := testResponseAuth(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to main: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", friendContent, "switch#1 Main")

	// A switch back to fork B shows "hello choom".
	switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkBID,
	})
	switchRR = testResponseAuth(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to fork B: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", choomContent, "switch#2 Fork B")

	// A switch to fork C shows the checkpoint content, "hello world".
	switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkCID,
	})
	switchRR = testResponseAuth(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to fork C: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", initialContent, "switch#3 Fork C")

	// Each round-trip asks for the content of the thread it names: Main, B, C, three times over. One
	// session serves the whole sequence.
	cookie, csrfToken := loginTestCSRF(t, s)
	roundTripSwitch := func(label, want string, threadID string) {
		switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": threadID,
		})
		withAuthCSRF(switchReq, cookie, csrfToken)
		switchRR = testResponse(t, s, switchReq)
		if switchRR.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", label, switchRR.Code, switchRR.Body.String())
		}
		verifyWorktreeContent(t, worktreePath, "file.txt", want, label)
	}

	roundTripSwitch("round2 Main", friendContent, mainThreadID)
	roundTripSwitch("round2 Fork B", choomContent, forkBID)
	roundTripSwitch("round2 Fork C", initialContent, forkCID)

	roundTripSwitch("round3 Main", friendContent, mainThreadID)
	roundTripSwitch("round3 Fork B", choomContent, forkBID)
	roundTripSwitch("round3 Fork C", initialContent, forkCID)

	// Round 4 reverses the order: C, B, Main, C, B, Main.
	roundTripSwitch("round4 Main", friendContent, mainThreadID)
	roundTripSwitch("round4 Fork B", choomContent, forkBID)
	roundTripSwitch("round4 Fork C", initialContent, forkCID)
	roundTripSwitch("round4 Fork B", choomContent, forkBID)
	roundTripSwitch("round4 Main", friendContent, mainThreadID)
}
