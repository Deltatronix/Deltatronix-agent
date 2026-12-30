package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// scripts/joint-budget.mjs (Home #583) stands in for the model server and sends one
// fixed job. It reads the same file, so a change here that the companion would refuse
// shows without a joint run.
func TestJointBudgetJobRunsOnTheLeasedCompanion(t *testing.T) {
	data, err := os.ReadFile("testdata/joint-model.json")
	if err != nil {
		t.Fatal(err)
	}
	var joint struct{ Request, Probe, Answer json.RawMessage }
	if err := json.Unmarshal(data, &joint); err != nil {
		t.Fatal(err)
	}
	var jobs atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"joint-synthetic"}]}`)
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte("dtx_probe")) {
				w.Write(joint.Probe)
				return
			}
			jobs.Add(1)
			w.Write(joint.Answer)
		default:
			http.NotFound(w, r) // not Ollama
		}
	}))
	t.Cleanup(model.Close)

	b := startLeased(t, model.URL, "joint-synthetic", nil)
	conn, caps := b.open(1)
	if !slices.Contains(caps.Capabilities, "llm.chat") {
		t.Fatalf("the stand-in did not pass the tool check: %v", caps.Capabilities)
	}
	b.write(conn, leasedJobFrame("LLM_CHAT_TOOLS", 1, 1, joint.Request))
	b.lease(conn, b.next(conn, "job.accept"), 30000)
	result := b.next(conn, "job.result")
	b.receipt(conn, result, "stored")
	if !result.OK || !strings.Contains(string(result.Result), `"content":"done"`) || jobs.Load() != 1 {
		t.Fatalf("want one answered job, got %d and %+v", jobs.Load(), result)
	}
}
