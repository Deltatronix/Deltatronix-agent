package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestPairedVisionBoundaries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() {
		log.SetOutput(old)
		if strings.Contains(logs.String(), "private-fixture") {
			t.Error("private input in log")
		}
	})
	var calls, downloads, redirects atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirects.Add(1) }))
	t.Cleanup(target.Close)
	image := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("sent credential to photo host")
		}
		switch r.URL.Path {
		case "/failed":
			http.Error(w, "private-fixture-download", 403)
		case "/redirect":
			http.Redirect(w, r, target.URL, 307)
		default:
			io.WriteString(w, "test image")
		}
	}))
	t.Cleanup(image.Close)
	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "" || bytes.Contains(body, []byte("private-fixture-url")) {
			t.Error("sent credential or image URL to model")
		}
		switch {
		case bytes.Contains(body, []byte("private-fixture-error")):
			http.Error(w, "private-fixture-error", 422)
		case bytes.Contains(body, []byte("private-fixture-redirect")):
			http.Redirect(w, r, target.URL, 307)
		case bytes.Contains(body, []byte("private-fixture-wait")):
			started <- struct{}{}
			select {
			case <-r.Context().Done():
				stopped <- struct{}{}
			case <-ctx.Done():
			}
		default:
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"cells\":[]}"}}]}`)
		}
	})
	conn := connectPairedChat(t, ctx, model.URL+"/v1", "", 0).Conn
	caps := readComputeReply(t, ctx, conn)
	if !slices.Contains(caps.Capabilities, "llm.vision") || slices.Contains(caps.Capabilities, "llm.chat") {
		t.Fatal("vision only expected")
	}
	send := func(id, kind, path string, params map[string]any) computeReply {
		t.Helper()
		payload := map[string]any{"model": "fixture-vision:4b", "prompt": "private-fixture-" + id,
			"files":          []any{map[string]string{"url": image.URL + path + "?private-fixture-url", "mediaType": "image/webp"}},
			"responseSchema": map[string]string{"type": "object"}}
		for k, v := range params {
			payload[k] = v
		}
		frame := map[string]any{"type": kind, "jobId": id, "payload": payload}
		if kind == "job.assign" {
			frame["jobType"] = "LLM_VISION"
		}
		if err := wsjson.Write(ctx, conn, frame); err != nil {
			t.Fatal(err)
		}
		reply := readComputeReply(t, ctx, conn)
		if reply.JobID != id {
			t.Fatal("unexpected response")
		}
		return reply
	}
	for _, bad := range []struct {
		id, kind string
		params   map[string]any
	}{
		{"unknown", "LLM_IMAGE", nil},
		{"unknown-action", "job.assign", map[string]any{"tools": []any{}}},
		{"override", "job.assign", map[string]any{"apiKey": "private-fixture-key"}},
		{"other-model", "job.assign", map[string]any{"model": "fixture-chat:7b"}},
		{"malformed", "job.assign", map[string]any{"files": "private-fixture"}},
	} {
		if reply := send(bad.id, bad.kind, "/photo", bad.params); reply.Type != "job.result" || reply.OK || reply.Error == "" {
			t.Fatalf("accepted %s", bad.id)
		}
	}
	if calls.Load() != 0 || downloads.Load() != 0 {
		t.Fatal("unsupported job made a request")
	}
	for _, run := range []struct{ id, kind, path, want string }{
		{"download", "job.assign", "/failed", "VISION_IMAGE_UNAVAILABLE: the photo could not be downloaded"},
		{"download-redirect", "job.assign", "/redirect", "VISION_IMAGE_UNAVAILABLE: the photo could not be downloaded"},
		{"error", "job.assign", "/photo", "VISION_BACKEND_UNAVAILABLE: status 422"},
		{"redirect", "job.assign", "/photo", "VISION_BACKEND_UNAVAILABLE: status 307"},
		{"wait", "job.assign", "/photo", visionCancelled},
		{"ok", "job.assign", "/photo", ""},
		{"legacy", "LLM_VISION", "/photo", ""},
		{"wait-revoked", "job.assign", "/photo", visionCancelled},
	} {
		if send(run.id, run.kind, run.path, nil).Type != "job.accept" {
			t.Fatalf("assignment %s failed", run.id)
		}
		if strings.HasPrefix(run.id, "wait") {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("model never started")
			}
			cancelFrame := map[string]any{"type": "job.cancel", "jobId": run.id}
			if run.id == "wait-revoked" {
				cancelFrame = map[string]any{"type": "config", "visionModels": []string{}}
			}
			if err := wsjson.Write(ctx, conn, cancelFrame); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("model request survived cancellation")
			}
		}
		reply := readComputeReply(t, ctx, conn)
		if run.id == "wait-revoked" && reply.Type == "capabilities" {
			if slices.Contains(reply.Capabilities, "llm.vision") {
				t.Fatal("withdrawn capability still advertised")
			}
			reply = readComputeReply(t, ctx, conn)
		}
		if reply.Type != "job.result" || reply.JobID != run.id || reply.Error != run.want || reply.OK != (run.want == "") || (reply.OK && string(reply.Result) != `{"cells":[]}`) || (!reply.OK && len(reply.Result) > 0) {
			t.Fatalf("wrong result for %s", run.id)
		}
	}
	if calls.Load() != 6 || downloads.Load() != 8 || redirects.Load() != 0 {
		t.Fatal("unexpected retry or redirect")
	}
}

// On reconnect the backend assigns queued photos before it sends config. They
// wait for the first advertisement, stay cancellable and are then judged by it.
func TestPhotoAssignedBeforeConfigWaitsForAdvertisement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() {
		log.SetOutput(old)
		for _, private := range []string{"synthetic-device", "/compute/ws", "private-fixture"} {
			if strings.Contains(logs.String(), private) {
				t.Errorf("%q in log", private)
			}
		}
	})
	var calls, downloads atomic.Int32
	image := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		io.WriteString(w, "test image")
	}))
	t.Cleanup(image.Close)
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"cells\":[]}"}}]}`)
	})
	paired := connectPairedChat(t, ctx, model.URL+"/v1", "", 0)
	conn := paired.Conn
	readComputeReply(t, ctx, conn)
	write := func(frame map[string]any) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, frame); err != nil {
			t.Fatal(err)
		}
	}
	assign := func(id string) {
		t.Helper()
		write(map[string]any{"type": "job.assign", "jobType": "LLM_VISION", "jobId": id, "payload": map[string]any{
			"model": "fixture-vision:4b", "prompt": "private-fixture",
			"files":          []any{map[string]string{"url": image.URL, "mediaType": "image/webp"}},
			"responseSchema": map[string]string{"type": "object"}}})
	}
	for _, installed := range []bool{true, false} {
		conn.CloseNow()
		select {
		case conn = <-paired.Connections:
		case <-ctx.Done():
			t.Fatal("agent did not reconnect")
		}
		t.Cleanup(func() { conn.CloseNow() })
		assign("cancelled")
		write(map[string]any{"type": "job.cancel", "jobId": "cancelled"})
		if reply := readComputeReply(t, ctx, conn); reply.JobID != "cancelled" || reply.Error != visionCancelled {
			t.Fatalf("waiting photo was not cancelled: %+v", reply)
		}
		assign("queued")
		models := []string{"fixture-vision:4b"}
		if !installed {
			models = []string{"fixture-not-installed"}
		}
		write(map[string]any{"type": "config", "visionModels": models})
		if reply := readComputeReply(t, ctx, conn); reply.Type != "capabilities" {
			t.Fatalf("queued photo ran or failed before the advertisement: %+v", reply)
		}
		reply := readChatResult(t, ctx, conn, "queued")
		if installed && !reply.OK || !installed && reply.Error != visionModelUnavailable {
			t.Fatalf("installed=%v: wrong queued photo result: %+v", installed, reply)
		}
	}
	if calls.Load() != 1 || downloads.Load() != 1 {
		t.Fatalf("want one photo request, got %d model calls and %d downloads", calls.Load(), downloads.Load())
	}
}

func TestVisionOnlyReturnsOneBoundedObject(t *testing.T) {
	for _, answer := range []string{
		`{"choices":[{"message":{"content":"{}","tool_calls":[{}]}}]}`,
		`{"choices":[{"message":{"content":"{}","function_call":{"name":"private-fixture"}}}]}`,
		`{"choices":[{"message":{"content":"{}"}},{"message":{"content":"{}"}}]}`,
		`{"choices":[{"message":{"content":"null"}}]}`,
		`{"choices":[{"message":{"role":"tool","content":"{}"}}]}`,
		`{"choices":[{"finish_reason":"length","message":{"content":"{}"}}]}`,
		`{"choices":[{"message":{"content":"{}","content":"{}"}}]}`,
		`{"choices":[{"message":{"content":"{}"}}]} {}`,
		strings.Repeat(" ", 1<<20) + `{"choices":[{"message":{"content":"{}"}}]}`,
		`{"choices":[{"message":{"content":"{\"x\":\"` + strings.Repeat("x", 256<<10) + `\"}"}}]}`,
	} {
		t.Run("reject", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
			defer server.Close()
			old := llmBase
			llmBase = server.URL + "/v1"
			defer func() { llmBase = old }()
			result, err := chat(context.Background(), "fixture", "private-fixture", nil, json.RawMessage(`{}`))
			if err == nil || len(result) != 0 || !strings.HasPrefix(err.Error(), "VISION_INVALID_RESPONSE") {
				t.Fatal("unexpected model output")
			}
		})
	}
}
