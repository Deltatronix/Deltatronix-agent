package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// leaseN is a lease, session or job ID in the form the Backend uses.
func leaseN(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

type wireFrame struct {
	Type         string          `json:"type"`
	JobID        string          `json:"jobId"`
	LeaseID      string          `json:"leaseId"`
	OK           bool            `json:"ok"`
	Error        string          `json:"error"`
	Retry        bool            `json:"retry"`
	Result       json.RawMessage `json:"result"`
	Capabilities []string        `json:"capabilities"`
	Leases       []heldLease     `json:"leases"`
}

// leasedBackend scripts the strict half of /compute/ws and the lease routes. The
// real companion loop runs against it; nothing else is contacted.
type leasedBackend struct {
	t       *testing.T
	ctx     context.Context
	conns   chan *websocket.Conn
	stopped chan struct{} // the connect loop returned
	mute    bool          // leave renewals unanswered
}

func startLeased(t *testing.T, modelURL, chatModel string, routes http.HandlerFunc) *leasedBackend {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	t.Cleanup(cancel)
	isolateUserConfig(t)
	t.Setenv("PATH", t.TempDir()) // no Docker
	oldBase, oldPause := llmBase, retryPause
	llmBase, retryPause = modelURL+"/v1", 5*time.Millisecond
	t.Cleanup(func() { llmBase, retryPause = oldBase, oldPause })
	settings := LLMSettings{BackendURL: llmBase, ChatModel: chatModel}
	if chatModel != "" {
		settings.ChatContextTokens = 8192
	}
	if err := writeLLMSettings(settings); err != nil {
		t.Fatal(err)
	}
	b := &leasedBackend{t: t, ctx: ctx, conns: make(chan *websocket.Conn, 4), stopped: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer leased-token" {
			t.Error("a request without the pairing token")
		}
		if r.URL.Path != "/compute/ws" {
			if !leaseIDPattern.MatchString(r.Header.Get("X-DTX-Device-Session")) || routes == nil {
				t.Errorf("unexpected request to %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			routes(w, r)
			return
		}
		if r.Header.Get("X-DTX-Transport") != "1" || r.Header.Get("Origin") != "" {
			t.Error("the upgrade must ask for leases and name no origin")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		b.conns <- conn
	}))
	t.Cleanup(server.Close)
	cfg := Config{APIURL: server.URL, AgentID: "leased-device", AgentToken: "leased-token"}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	go func() { connectLoop(ctx, cfg); close(b.stopped) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-b.stopped:
		case <-time.After(3 * time.Second):
			t.Error("the connect loop did not join its leased job")
		}
	})
	return b
}

func (b *leasedBackend) write(conn *websocket.Conn, frame map[string]any) {
	b.t.Helper()
	if err := wsjson.Write(b.ctx, conn, frame); err != nil {
		b.t.Fatal(err)
	}
}

func (b *leasedBackend) accept() *websocket.Conn {
	b.t.Helper()
	select {
	case conn := <-b.conns:
		b.t.Cleanup(func() { conn.CloseNow() })
		return conn
	case <-b.ctx.Done():
		b.t.Fatal("the companion did not connect")
		return nil
	}
}

// open starts a leased session and returns its first capabilities frame.
func (b *leasedBackend) open(session int) (*websocket.Conn, wireFrame) {
	b.t.Helper()
	conn := b.accept()
	b.write(conn, map[string]any{"type": "config", "visionModels": []string{"fixture-vision:4b"},
		"session": map[string]any{"id": leaseN(session), "expiresIn": 75000},
		"limits":  map[string]any{"resultFrameBytes": 286720, "renewEvery": 150}})
	return conn, b.next(conn, "capabilities")
}

// next reads one frame. It answers renewals on the way, except before the
// capabilities frame, which nothing may precede.
func (b *leasedBackend) next(conn *websocket.Conn, want string) wireFrame {
	b.t.Helper()
	for {
		var f wireFrame
		if err := wsjson.Read(b.ctx, conn, &f); err != nil {
			b.t.Fatalf("waiting for %s: %v", want, err)
		}
		if f.Type == want {
			return f
		}
		if f.Type != "job.renew" || want == "capabilities" {
			b.t.Fatalf("want %s, got %+v", want, f)
		}
		if !b.mute {
			b.lease(conn, f, 30000)
		}
	}
}

func (b *leasedBackend) lease(conn *websocket.Conn, f wireFrame, ms int) {
	b.t.Helper()
	b.write(conn, map[string]any{"type": "job.lease", "jobId": f.JobID, "leaseId": f.LeaseID, "expiresIn": ms})
}

func (b *leasedBackend) receipt(conn *websocket.Conn, f wireFrame, status string) {
	b.t.Helper()
	b.write(conn, map[string]any{"type": "job.receipt", "jobId": f.JobID, "leaseId": f.LeaseID, "status": status, "reason": "FIXTURE", "retryIn": 100})
}

func leasedJobFrame(jobType string, job, lease int, payload any) map[string]any {
	return map[string]any{"type": "job.assign", "jobId": leaseN(job), "jobType": jobType, "leaseId": leaseN(lease),
		"attempt": 1, "expiresIn": 30000, "runFor": 210000, "payload": payload}
}

func leasedPhotoFrame(job, lease int) map[string]any {
	return leasedJobFrame("LLM_VISION", job, lease, map[string]any{
		"model": "fixture-vision:4b", "prompt": "Find the bins.",
		"files":          []any{map[string]any{"input": 0, "mediaType": "image/webp"}},
		"responseSchema": map[string]any{"type": "object"}})
}

func leasedChatFrame(job, lease int) map[string]any {
	return leasedJobFrame("LLM_CHAT_TOOLS", job, lease, map[string]any{
		"model": "fixture-chat:7b", "maxTokens": 128,
		"messages": []any{map[string]any{"role": "user", "content": "Inspect U7."}},
		"tools":    json.RawMessage(`[{"type":"function","function":{"name":"inspect_component","strict":true,"parameters":{"type":"object"}}}]`)})
}

func fixturePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func serveInput(w http.ResponseWriter, kind string, data []byte) {
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-DTX-Content-SHA256", hashNative(data))
	w.Write(data)
}

const photoAnswer = `{"choices":[{"message":{"content":"{\"cells\":[]}"}}]}`

func TestLeasedPhotoWaitsForItsLeaseAndItsReceipt(t *testing.T) {
	var calls, reads atomic.Int32
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, photoAnswer)
	})
	photo := fixturePNG(t, 4, 4)
	b := startLeased(t, model.URL, "", func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/inputs/0") || r.Header.Get("X-DTX-Device-Session") != leaseN(1) {
			t.Errorf("unexpected input request %s", r.URL.Path)
		}
		serveInput(w, "image/png", photo)
	})
	conn, caps := b.open(1)
	if caps.Leases == nil || len(caps.Leases) != 0 || !slices.Equal(caps.Capabilities, []string{"llm.vision"}) {
		t.Fatalf("wrong first frame: %+v", caps)
	}

	b.write(conn, leasedPhotoFrame(10, 20))
	accept := b.next(conn, "job.accept")
	time.Sleep(50 * time.Millisecond)
	if accept.LeaseID != leaseN(20) || reads.Load() != 0 || calls.Load() != 0 {
		t.Fatal("work began before Backend confirmed the lease")
	}
	b.lease(conn, accept, 30000)
	first := b.next(conn, "job.result")
	if !first.OK || first.LeaseID != leaseN(20) || string(first.Result) != `{"cells":[]}` {
		t.Fatalf("wrong result: %+v", first)
	}
	b.receipt(conn, first, "retry")
	if again := b.next(conn, "job.result"); !again.OK || again.LeaseID != first.LeaseID || !bytes.Equal(again.Result, first.Result) {
		t.Fatalf("the repeated result differs: %+v", again)
	}
	b.receipt(conn, first, "stored")

	// The same lease never runs twice. The next frame belongs to the next lease.
	b.write(conn, leasedPhotoFrame(10, 20))
	b.write(conn, leasedPhotoFrame(11, 21))
	if next := b.next(conn, "job.accept"); next.LeaseID != leaseN(21) {
		t.Fatalf("a finished lease ran again: %+v", next)
	}
	if calls.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("want one read and one model call, got %d and %d", reads.Load(), calls.Load())
	}
}

// Signing out ends the jobs of that login. The device stays paired and connected,
// and a job of another person or lease is not touched.
func TestSignOutStopsOneLeaseAndKeepsThePairing(t *testing.T) {
	started, aborted := make(chan struct{}, 4), make(chan struct{}, 4)
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		aborted <- struct{}{}
	})
	photo := fixturePNG(t, 4, 4)
	b := startLeased(t, model.URL, "", func(w http.ResponseWriter, r *http.Request) { serveInput(w, "image/png", photo) })
	conn, _ := b.open(1)
	b.write(conn, leasedPhotoFrame(10, 20))
	b.lease(conn, b.next(conn, "job.accept"), 30000)
	<-started

	b.write(conn, map[string]any{"type": "job.cancel", "jobId": leaseN(12), "leaseId": leaseN(29), "reason": "LOGIN_ENDED"})
	if other := b.next(conn, "job.result"); other.OK || other.LeaseID != leaseN(29) {
		t.Fatalf("a lease that is not here must be answered as stopped: %+v", other)
	}
	select {
	case <-aborted:
		t.Fatal("another lease ended this job")
	case <-time.After(50 * time.Millisecond):
	}

	b.write(conn, map[string]any{"type": "job.cancel", "jobId": leaseN(10), "leaseId": leaseN(20), "reason": "LOGIN_ENDED"})
	stopped := b.next(conn, "job.result")
	if stopped.OK || stopped.Retry || stopped.LeaseID != leaseN(20) || !strings.HasPrefix(stopped.Error, "COMPUTE_CANCELLED") || len(stopped.Result) != 0 {
		t.Fatalf("wrong last frame of a cancelled job: %+v", stopped)
	}
	<-aborted
	b.receipt(conn, stopped, "refused")
	b.write(conn, leasedPhotoFrame(11, 21))
	if next := b.next(conn, "job.accept"); next.LeaseID != leaseN(21) {
		t.Fatal("the device takes no new work after a sign-out")
	}
	if cfg, err := loadConfig(); err != nil || cfg.AgentToken != "leased-token" || !cfg.Leased {
		t.Fatalf("a sign-out changed the pairing: %v", err)
	}
}

func TestLeasedJobSurvivesAShortDisconnect(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}, 4), make(chan struct{})
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-release:
			io.WriteString(w, photoAnswer)
		case <-r.Context().Done():
			t.Error("a short disconnect stopped the model")
		}
	})
	photo := fixturePNG(t, 4, 4)
	b := startLeased(t, model.URL, "", func(w http.ResponseWriter, r *http.Request) { serveInput(w, "image/png", photo) })
	held := []heldLease{{leaseN(10), leaseN(20)}}

	conn, _ := b.open(1)
	b.write(conn, leasedPhotoFrame(10, 20))
	b.lease(conn, b.next(conn, "job.accept"), 30000)
	<-started
	conn.CloseNow()
	time.Sleep(100 * time.Millisecond)
	if _, ok := claimIdleJobSlot(); ok {
		t.Fatal("an update could restart the agent during a job without a connection")
	}

	conn, caps := b.open(2)
	if !slices.Equal(caps.Leases, held) || !slices.Contains(caps.Capabilities, "llm.vision") {
		t.Fatalf("the running job was not named: %+v", caps)
	}
	b.lease(conn, b.next(conn, "job.renew"), 30000)
	close(release)
	first := b.next(conn, "job.result")
	conn.CloseNow() // the receipt is lost

	conn, caps = b.open(3)
	if !slices.Equal(caps.Leases, held) {
		t.Fatalf("the unconfirmed result was not named: %+v", caps)
	}
	again := b.next(conn, "job.result")
	if !first.OK || !again.OK || again.LeaseID != first.LeaseID || !bytes.Equal(first.Result, again.Result) {
		t.Fatalf("the result changed: %+v then %+v", first, again)
	}
	b.receipt(conn, again, "stored")
	if calls.Load() != 1 {
		t.Fatalf("the model ran %d times", calls.Load())
	}
}

func TestLeaseWithoutRenewalStopsTheJobSilently(t *testing.T) {
	started, aborted := make(chan struct{}, 4), make(chan struct{}, 4)
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		aborted <- struct{}{}
	})
	photo := fixturePNG(t, 4, 4)
	b := startLeased(t, model.URL, "", func(w http.ResponseWriter, r *http.Request) { serveInput(w, "image/png", photo) })
	conn, _ := b.open(1)
	b.mute = true
	b.write(conn, leasedPhotoFrame(10, 20))
	b.lease(conn, b.next(conn, "job.accept"), 1000)
	<-started
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("the job outlived its lease")
	}
	time.Sleep(50 * time.Millisecond)
	// A late confirmation revives nothing, and no result may come before this accept.
	b.lease(conn, wireFrame{JobID: leaseN(10), LeaseID: leaseN(20)}, 30000)
	b.write(conn, leasedPhotoFrame(10, 21))
	if next := b.next(conn, "job.accept"); next.LeaseID != leaseN(21) {
		t.Fatalf("wrong frame after a lost lease: %+v", next)
	}
}

func TestLeasedInputsAreBoundedBeforeTheModel(t *testing.T) {
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) { t.Error("a refused photo reached the model") })
	good := fixturePNG(t, 4, 4)
	cases := []struct {
		name, want string
		reads      int32
		answer     func(w http.ResponseWriter, r *http.Request)
	}{
		{"too many bytes", "VISION_IMAGE_UNAVAILABLE", 1, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "8388608") // the body never has to be read
			w.WriteHeader(http.StatusOK)
		}},
		{"too many pixels", "VISION_IMAGE_LIMIT", 1, func(w http.ResponseWriter, r *http.Request) {
			serveInput(w, "image/png", fixturePNG(t, leasedPhoto.edge+1, 1))
		}},
		{"other digest", "VISION_IMAGE_UNAVAILABLE", 1, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-DTX-Content-SHA256", hashNative([]byte("other")))
			w.Write(good)
		}},
		{"other type", "VISION_IMAGE_INVALID", 1, func(w http.ResponseWriter, r *http.Request) { serveInput(w, "image/webp", good) }},
		{"no image", "VISION_IMAGE_INVALID", 1, func(w http.ResponseWriter, r *http.Request) { serveInput(w, "image/png", []byte("text")) }},
		{"redirect", "VISION_IMAGE_UNAVAILABLE", 1, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }},
		{"job over", "VISION_IMAGE_UNAVAILABLE", 1, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "private-fixture", http.StatusConflict) }},
		{"busy", "VISION_IMAGE_UNAVAILABLE", 2, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "private-fixture", http.StatusServiceUnavailable)
		}},
	}
	reads := make([]atomic.Int32, len(cases))
	b := startLeased(t, model.URL, "", func(w http.ResponseWriter, r *http.Request) {
		for i := range cases {
			if r.URL.Path == "/compute/leases/"+leaseN(100+i)+"/inputs/0" {
				reads[i].Add(1)
				cases[i].answer(w, r)
				return
			}
		}
		t.Errorf("unexpected request to %s", r.URL.Path)
	})
	conn, _ := b.open(1)
	for i, c := range cases {
		b.write(conn, leasedPhotoFrame(50+i, 100+i))
		b.lease(conn, b.next(conn, "job.accept"), 30000)
		result := b.next(conn, "job.result")
		if result.OK || result.Retry || !strings.HasPrefix(result.Error, c.want+": ") || strings.Contains(result.Error, "private-fixture") || reads[i].Load() != c.reads {
			t.Errorf("%s: got %+v after %d reads", c.name, result, reads[i].Load())
		}
		b.receipt(conn, result, "refused")
	}
}

func TestLeasedRefusalsAndRepeats(t *testing.T) {
	var calls atomic.Int32
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, fixtureChatReply)
	})
	b := startLeased(t, model.URL, "fixture-chat:7b", nil)
	conn, caps := b.open(1)
	if !slices.Contains(caps.Capabilities, "llm.chat") {
		t.Fatalf("local chat needs no hosted plan: %v", caps.Capabilities)
	}
	b.write(conn, leasedChatFrame(10, 20))
	b.lease(conn, b.next(conn, "job.accept"), 30000)
	answer := b.next(conn, "job.result")
	if !answer.OK || calls.Load() != 1 {
		t.Fatalf("chat failed: %+v", answer)
	}
	b.receipt(conn, answer, "stored")

	change := func(frame map[string]any, key string, value any) map[string]any {
		frame[key] = value
		return frame
	}
	for i, c := range []struct {
		name, want string
		frame      map[string]any
	}{
		{"repeated chat", "COMPUTE_DUPLICATE_JOB", leasedChatFrame(10, 30)},
		{"second chat run", "COMPUTE_INVALID_ASSIGNMENT", change(leasedChatFrame(11, 31), "attempt", 2)},
		{"third photo run", "COMPUTE_INVALID_ASSIGNMENT", change(leasedPhotoFrame(12, 32), "attempt", 3)},
		{"no time", "COMPUTE_INVALID_ASSIGNMENT", change(leasedPhotoFrame(13, 33), "expiresIn", 0)},
		{"unknown member", "COMPUTE_INVALID_ASSIGNMENT", change(leasedPhotoFrame(14, 34), "url", "https://private.invalid")},
		{"unknown type", "UNSUPPORTED_JOB_TYPE", leasedJobFrame("PACK_NATIVE", 15, 35, map[string]any{})},
		{"photo address", "VISION_INVALID_REQUEST", leasedJobFrame("LLM_VISION", 16, 36, map[string]any{
			"model": "fixture-vision:4b", "prompt": "p", "responseSchema": map[string]any{},
			"files": []any{map[string]any{"url": "https://private.invalid/a.webp", "mediaType": "image/webp"}}})},
		{"no Docker", "SHAPE_UNAVAILABLE", leasedJobFrame("SHAPE_NATIVE", 17, 37, leasedPartPayload(t, leaseN(37), "regenerate", nil, nil))},
		{"assembly", "SHAPE_INVALID_REQUEST", leasedJobFrame("SHAPE_NATIVE", 18, 38, map[string]any{"contractVersion": 2})},
	} {
		b.write(conn, c.frame)
		refused := b.next(conn, "job.result")
		if refused.OK || refused.Retry || refused.LeaseID != leaseN(30+i) || !strings.HasPrefix(refused.Error, c.want+": ") {
			t.Errorf("%s: got %+v", c.name, refused)
		}
		b.receipt(conn, refused, "refused")
	}
	if calls.Load() != 1 {
		t.Fatalf("a refused job reached the model: %d calls", calls.Load())
	}

	// Only a run that never started may ask for another one.
	var free func()
	for ok := false; !ok; {
		if free, ok = claimIdleJobSlot(); !ok {
			if b.ctx.Err() != nil {
				t.Fatal("the job slot stayed taken")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	b.write(conn, leasedPhotoFrame(19, 40))
	busy := b.next(conn, "job.result")
	free()
	if busy.OK || !busy.Retry || !strings.HasPrefix(busy.Error, "COMPUTE_DEVICE_BUSY: ") {
		t.Fatalf("wrong refusal during an update: %+v", busy)
	}
}

func TestLeasedPairingNeverUsesTheOlderProtocolAgain(t *testing.T) {
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) { t.Error("a refused server reached the model") })
	b := startLeased(t, model.URL, "", nil)
	// A session that cannot be read is no older server either.
	conn := b.accept()
	b.write(conn, map[string]any{"type": "config", "visionModels": []string{"fixture-vision:4b"}, "session": "private"})
	if _, data, err := conn.Read(b.ctx); err == nil {
		t.Fatalf("an unreadable session was served: %s", data)
	}
	if cfg, err := loadConfig(); err != nil || cfg.Leased {
		t.Fatal("no session was opened yet", err)
	}

	conn, _ = b.open(1)
	if cfg, err := loadConfig(); err != nil || !cfg.Leased || cfg.AgentToken != "leased-token" {
		t.Fatal("the choice does not outlive a restart", err)
	}
	conn.CloseNow()
	for _, frame := range []map[string]any{
		{"type": "config", "visionModels": []string{"fixture-vision:4b"}},
		{"type": "job.assign", "jobType": "LLM_VISION", "jobId": "older", "payload": map[string]any{
			"model": "fixture-vision:4b", "prompt": "p", "files": []any{map[string]any{"url": "http://127.0.0.1:1/a", "mediaType": "image/png"}}, "responseSchema": map[string]any{}}},
	} {
		conn = b.accept()
		b.write(conn, frame)
		if _, data, err := conn.Read(b.ctx); err == nil {
			t.Fatalf("the older protocol was served: %s", data)
		}
	}
}

func TestSilentServerEndsTheSession(t *testing.T) {
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {})
	b := startLeased(t, model.URL, "", nil)
	conn := b.accept()
	b.write(conn, map[string]any{"type": "config", "visionModels": []string{"fixture-vision:4b"}, "session": map[string]any{"id": leaseN(1), "expiresIn": 1500}})
	b.next(conn, "capabilities")
	b.write(conn, map[string]any{"type": "session", "expiresIn": 1500})
	if _, _, err := conn.Read(b.ctx); err == nil || b.ctx.Err() != nil {
		t.Fatal("a session without a sign of the server stayed open")
	}
	b.open(2)
}

func TestRemovedLeasedPairingStopsAndKeepsItsConfig(t *testing.T) {
	model := chatModelServer(t, func(w http.ResponseWriter, r *http.Request) {})
	b := startLeased(t, model.URL, "", nil)
	conn, _ := b.open(1)
	_ = conn.Close(4401, "unauthorized")
	select {
	case <-b.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the companion kept asking for a removed pairing")
	}
	statusMu.Lock()
	status := statusCurrent
	statusMu.Unlock()
	if cfg, err := loadConfig(); err != nil || cfg.AgentToken == "" || status != statusPairingGone {
		t.Fatalf("status %q, config error %v", status, err)
	}
}

func TestPassingFaultsKeepTheirBackoff(t *testing.T) {
	for _, code := range []websocket.StatusCode{websocket.StatusInternalError, closeSessionEnded, 4426} {
		t.Run(fmt.Sprint(int(code)), func(t *testing.T) {
			waits := observeReconnectWaits(t, []websocket.StatusCode{code, code})
			assertReconnectWait(t, waits[0], backoffMin)
			assertReconnectWait(t, waits[1], 2*backoffMin)
		})
	}
}

// heldJob is a desk with one confirmed job and no connection.
func heldJob(t *testing.T, apiURL string) (*leaseDesk, *leasedJob) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(stop)
	soon := time.Now().Add(time.Minute)
	j := &leasedJob{id: leaseN(10), lease: leaseN(20), ctx: ctx, stop: stop, runUntil: soon, until: soon, started: true, accepted: true,
		session: leaseN(1), nudge: make(chan struct{}, 1)}
	d := &leaseDesk{cfg: Config{APIURL: apiURL, AgentToken: "leased-token"}, session: leaseN(1), sessionUntil: soon,
		renewEvery: time.Hour, frameBytes: maxResultFrame, job: j, runs: 1, changed: make(chan struct{})}
	return d, j
}

// A run that does not stop, such as a hung Docker call, keeps the device busy for
// every later job, not only for the first one that waited for it.
func TestARunThatDoesNotStopBlocksEveryLaterJob(t *testing.T) {
	old := drainWait
	drainWait = 20 * time.Millisecond
	t.Cleanup(func() { drainWait = old })
	d, stuck := heldJob(t, t.TempDir()) // the address only has to differ from every other test run
	d.parent = context.Background()
	t.Cleanup(d.close)
	a := &agent{desk: d, cfg: d.cfg, visionModels: []string{"fixture-vision:4b"}, lastCap: true}
	assign := func(n int) {
		t.Helper()
		data, err := json.Marshal(leasedPhotoFrame(n, 100+n))
		if err != nil {
			t.Fatal(err)
		}
		d.assign(a, leaseN(100+n), leaseN(n), data)
	}
	wait := func(what string, reached func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			d.mu.Lock()
			ok := reached()
			d.mu.Unlock()
			if ok {
				return
			}
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	for _, n := range []int{11, 12} {
		assign(n)
		var final json.RawMessage
		wait("a job began beside the earlier run", func() bool { final = d.job.final; return final != nil })
		var frame wireFrame
		if err := json.Unmarshal(final, &frame); err != nil || !frame.Retry || !strings.HasPrefix(frame.Error, "COMPUTE_DEVICE_BUSY: ") {
			t.Fatalf("job %d: got %s", n, final)
		}
		d.receipt(leasedFrame{JobID: leaseN(n), LeaseID: leaseN(100 + n), Status: "refused"})
		wait("the refused job was kept", func() bool { return d.job == nil })
		if !d.holding() {
			t.Fatal("an update or a recovery could begin during the run")
		}
	}
	d.finish(stuck, nil, errLeaseFailed)
	assign(13)
	wait("the device stayed busy after the run had stopped", func() bool { return d.job.started })
}

func TestShapeWaitsUntilTheDeviceIsClean(t *testing.T) {
	d, _ := heldJob(t, t.TempDir())
	a := &agent{desk: d, cfg: d.cfg, nativeCap: true, nativeReady: true}
	payload, err := json.Marshal(leasedPartPayload(t, leaseN(20), "regenerate", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	f := leasedAssignment{JobType: "SHAPE_NATIVE", JobID: leaseN(10), LeaseID: leaseN(20), Attempt: 1, Payload: payload}
	d.setUnclean(true)
	if _, err := a.leasedWork(f); err != errShapeDevice {
		t.Fatalf("a Shape job could run beside a container that was left behind: %v", err)
	}
	d.setUnclean(false)
	if _, err := a.leasedWork(f); err != nil {
		t.Fatal(err)
	}
}

func TestFramesOfAnotherLeaseChangeNothing(t *testing.T) {
	d, j := heldJob(t, "")
	until := j.until
	d.confirm(leasedFrame{JobID: j.id, LeaseID: leaseN(21), ExpiresIn: 1})
	d.confirm(leasedFrame{JobID: leaseN(11), LeaseID: j.lease, ExpiresIn: 1})
	d.finish(j, json.RawMessage(`{}`), nil)
	d.receipt(leasedFrame{JobID: j.id, LeaseID: leaseN(21), Status: "refused"})
	d.receipt(leasedFrame{JobID: j.id, LeaseID: j.lease, Status: "unknown"})
	if !j.until.Equal(until) || j.settled || j.final == nil {
		t.Fatal("a stale or unknown frame changed the job")
	}
	j.until = time.Now().Add(-time.Second)
	d.confirm(leasedFrame{JobID: j.id, LeaseID: j.lease, ExpiresIn: 30000})
	if !j.lost {
		t.Fatal("a late confirmation revived the lease")
	}
}

func TestLeasedResultsAreBoundedAndFailuresPrivate(t *testing.T) {
	for _, c := range []struct {
		name, want string
		result     json.RawMessage
		err        error
	}{
		{"private error", "COMPUTE_FAILED: ", nil, errors.New("open /home/private-fixture/document.json")},
		{"fixed error", "SHAPE_RUN_FAILED: ", nil, errShapeRun},
		{"large result", "COMPUTE_RESULT_LIMIT: ", json.RawMessage(`"` + strings.Repeat("x", maxResultFrame) + `"`), nil},
	} {
		d, j := heldJob(t, "")
		d.finish(j, c.result, c.err)
		var frame wireFrame
		if err := json.Unmarshal(j.final, &frame); err != nil || frame.OK || !strings.HasPrefix(frame.Error, c.want) || strings.Contains(frame.Error, "private-fixture") {
			t.Errorf("%s: got %s", c.name, j.final)
		}
	}
	d, j := heldJob(t, "")
	d.abandon()
	d.finish(j, json.RawMessage(`{"private":"late"}`), nil)
	if j.final != nil {
		t.Fatal("a job without a lease kept a result to send")
	}
}

func TestOnlyTheSavedPairingIsMarkedLeased(t *testing.T) {
	isolateUserConfig(t)
	old := Config{APIURL: "https://api.invalid", AgentID: "old", AgentToken: "old-token"}
	if err := recordLeased(old); err != nil {
		t.Fatal("no saved pairing needs no note", err)
	}
	replaced := Config{APIURL: "https://api.invalid", AgentID: "new", AgentToken: "new-token"}
	if err := errors.Join(saveConfig(replaced), recordLeased(old)); err != nil {
		t.Fatal(err)
	}
	if got, err := loadConfig(); err != nil || got != replaced {
		t.Fatalf("a replaced pairing changed the saved one: %+v %v", got, err)
	}
	if err := recordLeased(replaced); err != nil {
		t.Fatal(err)
	}
	replaced.Leased = true
	if got, err := loadConfig(); err != nil || got != replaced {
		t.Fatalf("the pairing was not marked: %+v %v", got, err)
	}
	path, _ := configPath()
	if left, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".config-*")); err != nil || len(left) != 0 {
		t.Fatalf("a temporary config with the token was left behind: %v", left)
	}
}

// Disconnecting or pairing again can meet the first leased session of the old pairing.
func TestTheLeasedNoteBringsNoPairingBack(t *testing.T) {
	isolateUserConfig(t)
	old := Config{APIURL: "https://api.invalid", AgentID: "old", AgentToken: "old-token"}
	replacement := Config{APIURL: "https://api.invalid", AgentID: "new", AgentToken: "new-token"}
	for i := range 50 {
		if err := saveConfig(old); err != nil {
			t.Fatal(err)
		}
		noted := make(chan error, 1)
		go func() { noted <- recordLeased(old) }()
		deleted := i%2 == 0
		var err error
		if deleted {
			err = deleteConfig()
		} else {
			err = saveConfig(replacement)
		}
		if err := errors.Join(err, <-noted); err != nil {
			t.Fatal(err)
		}
		got, err := loadConfig()
		if deleted && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a deleted pairing came back: %v", err)
		}
		if !deleted && (err != nil || got != replacement) {
			t.Fatalf("the new pairing was overwritten: %v", err)
		}
	}
}

func TestPrivateRequestsAvoidPlainProxies(t *testing.T) {
	if visionHTTP.Transport.(*http.Transport).Proxy != nil {
		t.Error("a model request can go through a proxy")
	}
	plain := httptest.NewRequest(http.MethodGet, "http://photos.invalid/a", nil)
	if proxy, err := apiHTTP.Transport.(*http.Transport).Proxy(plain); proxy != nil || err != nil {
		t.Error("a plain HTTP request can go through a proxy")
	}
}

func TestRuntimeArchiveIsKeptByItsDigest(t *testing.T) {
	isolateUserConfig(t)
	downloads := 0
	get := func(data string) []byte {
		t.Helper()
		got, err := keptArchive(hashNative([]byte(data)), int64(len(data)), func() ([]byte, error) { downloads++; return []byte(data), nil })
		if err != nil || string(got) != data {
			t.Fatalf("got %q, %v", got, err)
		}
		return got
	}
	get("first")
	get("first")
	if downloads != 1 {
		t.Fatalf("the kept archive was downloaded %d times", downloads)
	}
	dir, _ := agentConfigDir()
	path := filepath.Join(dir, "shape-runtime", hashNative([]byte("first"))+".tgz")
	if err := os.WriteFile(path, []byte("fir$t"), 0o600); err != nil {
		t.Fatal(err)
	}
	get("first")
	get("second")
	if left, _ := filepath.Glob(filepath.Join(dir, "shape-runtime", "*")); downloads != 3 || len(left) != 1 {
		t.Fatalf("%d downloads, kept %v", downloads, left)
	}
	if _, err := keptArchive(hashNative([]byte("signed")), 6, func() ([]byte, error) { return []byte("forged"), nil }); err == nil {
		t.Fatal("an archive with another digest was accepted")
	}
}
