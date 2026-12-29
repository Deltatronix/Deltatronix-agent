package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const (
	backoffMin = 1 * time.Second
	backoffMax = 60 * time.Second
)

// reprobeEvery is a var so a test can tick the idle loop quickly.
var reprobeEvery = 60 * time.Second

// cmdRun sets up logging, then either shows the GUI window (default) or runs the
// headless connect loop. headless (via --headless or no display) forces the loop
// with no GUI, keeping server/systemd/Docker deployments working. The GUI handles
// the unpaired case itself (pairing happens in-window); the headless path
// requires an already-paired config.
func cmdRun(headless bool) error {
	settings := loadLLMSettings()
	setupLogging(settings)
	llmBase = settings.BackendURL

	if !headless && !noDisplay() {
		return runGUI() // opens the window; owns the connect loop; blocks until Quit
	}

	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("not paired (run `dtx-agent pair <code>` first): %w", err)
	}
	connectForever(cfg)
	return nil
}

// connectForever runs the connect loop and the self-update check until the
// process exits — the headless entrypoint.
func connectForever(cfg Config) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go autoUpdate(ctx, restartHeadless)
	connectLoop(ctx, cfg)
}

// connectLoop serves and reconnects with jittered backoff, broadcasting status
// as the connection state changes, until ctx is cancelled. The GUI cancels ctx
// (via supervisor.stop) to disconnect live; headless passes a background ctx.
func connectLoop(ctx context.Context, cfg Config) {
	url := wsURL(cfg.APIURL)
	log.Printf("dtx-agent starting")
	setStatus(statusConnecting)

	backoff := backoffMin
	for {
		if ctx.Err() != nil {
			return
		}
		connected, err := serve(ctx, cfg, url)
		// An upgrade can precede application authentication or a policy rejection.
		// Keep retrying transient backend failures, without resetting their backoff.
		closeStatus := websocket.CloseStatus(err)
		if connected && closeStatus != websocket.StatusCode(4401) && closeStatus != websocket.StatusPolicyViolation {
			backoff = backoffMin
		}
		// Close reasons and transport errors can quote server text and addresses.
		switch {
		case closeStatus != -1:
			log.Printf("connection ended: close status %d", closeStatus)
		case connected:
			log.Printf("connection ended: connection lost")
		case err != nil:
			log.Printf("connection ended: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		setStatus(statusReconnecting)
		wait := jitter(backoff)
		log.Printf("reconnecting in %s", wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, backoffMax)
	}
}

// supervisor runs connectLoop under a cancellable context so the GUI can pair
// (start) and disconnect (stop) without restarting the process. Unused in the
// headless build, which calls connectForever directly.
type supervisor struct {
	mu     sync.Mutex
	cancel context.CancelFunc
}

// start launches the connect loop for cfg if not already running.
func (s *supervisor) start(cfg Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go connectLoop(ctx, cfg)
}

// stop cancels the connect loop and resets status to unpaired.
func (s *supervisor) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	setStatus(statusNotPaired)
}

func jitter(d time.Duration) time.Duration {
	// 50–100% of d, so simultaneous agents don't reconnect in lockstep.
	return time.Duration(float64(d) * (0.5 + rand.Float64()*0.5))
}

// agent holds one live connection's state.
type agent struct {
	cfg  Config
	conn *websocket.Conn
	ctx  context.Context

	jobsWG         sync.WaitGroup // jobs and the reprobe loop; joined on disconnect
	writeMu        sync.Mutex     // serializes conn.Write (one writer at a time)
	settings       LLMSettings
	probeRequested chan struct{}

	mu             sync.Mutex
	visionModels   []string
	visionJobID    string
	configRevision uint64
	configured     bool
	advertised     bool    // whether a capabilities frame has been sent this connection
	lastCap        bool    // last advertised llm.vision state
	chatReady      bool    // last advertised llm.chat state; gates chat admission
	chatProbed     bool    // chatReady holds a tool-probe result for the installed model
	bytesPerToken  float64 // the chat model's measured request bytes per token
	hintShown      bool
	busy           bool
	nativeLeases   map[string]nativeLease
	nativeCap      bool
	nativeReady    bool
	jobs           map[string]context.CancelFunc
	probed         chan struct{}                      // closed on the first advertisement; nil unless a photo job waits for it
	refusals       map[[sha256.Size]byte]refusedRound // owned by the single active chat job

	packRegistration *runnerRegistration
	packRegistered   bool
}

// Retain tombstones across reconnects, scoped to the exact pairing identity.
// Unexpired entries are never evicted to admit new work.
var chatReplay = struct {
	sync.Mutex
	jobs map[chatReplayKey]time.Time
}{jobs: make(map[chatReplayKey]time.Time)}

type chatReplayKey struct {
	profile [32]byte
	jobID   string
}

func claimChatJob(cfg Config, jobID string, busy bool) string {
	key := chatReplayKey{profile: sha256.Sum256([]byte(cfg.APIURL + "\x00" + cfg.AgentID + "\x00" + cfg.AgentToken)), jobID: jobID}
	now := time.Now()
	chatReplay.Lock()
	defer chatReplay.Unlock()
	for key, until := range chatReplay.jobs {
		if !now.Before(until) {
			delete(chatReplay.jobs, key)
		}
	}
	if _, ok := chatReplay.jobs[key]; ok {
		return "CHAT_DUPLICATE_JOB: use a new jobId; this pairing already accepted this job"
	}
	if busy {
		return "agent busy: one job at a time"
	}
	if len(chatReplay.jobs) >= 4096 {
		return "CHAT_REPLAY_LIMIT: replay protection is full; wait for its one-hour retention window"
	}
	chatReplay.jobs[key] = now.Add(time.Hour)
	return ""
}

// serve dials, runs the read loop until the connection drops, and reports
// whether the dial succeeded (so the caller can reset backoff).
func serve(parent context.Context, cfg Config, url string) (connected bool, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + cfg.AgentToken}},
	})
	if err != nil {
		if resp != nil {
			return false, fmt.Errorf("handshake refused with HTTP status %d", resp.StatusCode)
		}
		return false, errors.New("compute server unreachable")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	log.Printf("connected")
	setStatus("Connected")

	recoveryErr := reconcileNativeContainers(ctx, cfg.AgentID)
	if recoveryErr != nil {
		log.Printf("native recovery unavailable: %v", recoveryErr)
	}
	a := &agent{nativeReady: recoveryErr == nil, cfg: cfg, conn: conn, ctx: ctx, settings: loadLLMSettings(), jobs: map[string]context.CancelFunc{}, probeRequested: make(chan struct{}, 1)}
	// A self-update restarts only while this connection's job slot is free.
	jobSlot.Lock()
	jobSlot.a = a
	jobSlot.Unlock()
	defer func() {
		jobSlot.Lock()
		if jobSlot.a == a {
			jobSlot.a = nil
		}
		jobSlot.Unlock()
	}()
	defer func() { cancel(); a.jobsWG.Wait() }()
	a.launchJob(a.reprobeLoop)

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return true, err
		}
		a.dispatch(data)
	}
}

func (a *agent) send(v any) {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	a.sendLocked(v)
}

// sendLocked requires writeMu; capability admission shares this write owner.
func (a *agent) sendLocked(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("marshal frame failed")
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	if err := a.conn.Write(ctx, websocket.MessageText, b); err != nil {
		log.Printf("write frame failed")
	}
}

func (a *agent) dispatch(data []byte) {
	if a.onPackRunnerFrame(data) {
		return
	}
	// Shape native frames route first, so the chat envelope checks below never
	// refuse them.
	var native struct {
		Type      string          `json:"type"`
		JobType   string          `json:"jobType"`
		JobID     string          `json:"jobId"`
		LeaseID   string          `json:"leaseId"`
		ExpiresAt int64           `json:"expiresAt"`
		Payload   json.RawMessage `json:"payload"`
	}
	_ = json.Unmarshal(data, &native)
	if native.Type == "job.lease" {
		a.onNativeLease(native.JobID, native.LeaseID, native.ExpiresAt)
		return
	}
	if native.Type == "SHAPE_NATIVE" || (native.Type == "job.assign" && native.JobType == "SHAPE_NATIVE") {
		var p nativePayload
		if err := json.Unmarshal(native.Payload, &p); err != nil {
			a.rejectMalformedNativeJob(native.JobID, native.Payload)
			return
		}
		a.launchJob(func() { a.runNativeJob(native.JobID, &p) })
		return
	}

	var header struct {
		Type    string          `json:"type"`
		JobType json.RawMessage `json:"jobType"`
		JobID   string          `json:"jobId"`
	}
	if json.Unmarshal(data, &header) != nil {
		log.Printf("bad compute frame")
		return
	}
	reject := func(message string) {
		if validChatName(header.JobID, 128) {
			a.send(resultFrame(header.JobID, nil, message))
		}
	}
	var jobType string
	if header.JobType != nil {
		if json.Unmarshal(header.JobType, &jobType) != nil || jobType == "" {
			reject("UNSUPPORTED_JOB_TYPE")
			return
		}
		if checkChatJSON(data) != nil || header.Type != "job.assign" {
			reject("CHAT_INVALID_REQUEST: use a unique-member job.assign envelope")
			return
		}
	}
	if jobType == "LLM_CHAT_TOOLS" || header.Type == "LLM_CHAT_TOOLS" {
		a.mu.Lock()
		bytesPerToken := a.bytesPerToken
		a.mu.Unlock()
		job, err := decodeChatAssignment(data, a.settings, bytesPerToken)
		if err != nil {
			reject(err.Error())
			return
		}
		a.runJob(job.JobID, nil, &job)
		return
	}
	if jobType != "" && jobType != "LLM_VISION" {
		reject("UNSUPPORTED_JOB_TYPE")
		return
	}
	var f Frame
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("bad compute frame")
		// The backend holds this device's slot until an assignment gets a result.
		if header.Type == "job.assign" || header.Type == "LLM_VISION" {
			reject(visionInvalidRequest)
		}
		return
	}
	switch routeFrame(f) {
	case kindConfig:
		a.onConfig(f.VisionModels)
	case kindCancel:
		a.cancelJob(f.JobID)
	case kindAssign:
		// Strictly decode only the vision payload. This also supports the
		// older assignment spelling without accepting unknown model actions.
		var payload VisionPayload
		if !validChatName(f.JobID, 128) || decodeChatJSON(native.Payload, &payload) != nil ||
			!validChatName(payload.Model, 200) || payload.Prompt == "" || len(payload.Files) != 1 ||
			len(payload.ResponseSchema) == 0 {
			reject(visionInvalidRequest)
			return
		}
		a.runJob(f.JobID, &payload, nil)
	default:
		if f.Payload != nil {
			reject("UNSUPPORTED_JOB_TYPE")
		}
		log.Printf("ignoring unknown compute frame")
	}
}

func (a *agent) onConfig(visionModels []string) {
	a.mu.Lock()
	firstConfig := !a.configured
	if !slices.Equal(a.visionModels, visionModels) && a.visionJobID != "" {
		// A previous vision capability no longer grants this job execution.
		a.jobs[a.visionJobID]()
	}
	a.visionModels = visionModels
	a.configRevision++
	a.configured = true
	a.mu.Unlock()
	// The server config follows authenticated gateway listener installation.
	if firstConfig {
		a.registerPackRunner()
		a.launchJob(a.runAutomaticPack)
		a.launchJob(a.packFoamLoop)
	}
	select {
	case a.probeRequested <- struct{}{}:
	default:
	}
}

func (a *agent) reprobeLoop() {
	t := time.NewTicker(reprobeEvery)
	defer t.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
		case <-a.probeRequested:
		}
		// Coalesce config changes; a change during probing stays queued.
		select {
		case <-a.probeRequested:
		default:
		}
		a.probeAndAdvertise()
	}
}

// probeAndAdvertise probes Ollama and sends a capabilities frame on first
// advertisement or whenever a verified vision/chat capability changes.
func (a *agent) probeAndAdvertise() {
	a.mu.Lock()
	if !a.configured || a.busy {
		a.mu.Unlock()
		return // wait for the server's config frame before deciding
	}
	models := a.visionModels
	revision := a.configRevision
	hasChat, chatProbed, bytesPerToken := a.chatReady, a.chatProbed, a.bytesPerToken
	a.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(a.ctx, chatTimeout)
	defer cancel()
	installed, probeErr := probeModels(probeCtx)
	has := probeErr == nil && hasVisionModel(installed, models)
	// The tool probe runs real inference, so it runs once per connection and
	// again only after the selected model leaves and returns to /models.
	// Settings changes restart the agent, which starts a new connection.
	chatInstalled := false
	if localChatSettings(a.settings) {
		listed, err := probeModelsAt(probeCtx, strings.TrimRight(a.settings.BackendURL, "/"), localChatHTTP)
		chatInstalled = err == nil && slices.Contains(listed, a.settings.ChatModel)
		if chatInstalled && !chatProbed {
			ratio, err := probeLocalChat(probeCtx, a.settings, listed)
			hasChat, bytesPerToken = err == nil, ratio
			if err != nil {
				log.Printf("local chat probe failed")
			}
		}
	}
	if !chatInstalled {
		hasChat = false
	}

	a.mu.Lock()
	ready := a.nativeReady
	busy := a.busy // a job may have started since the check above
	a.mu.Unlock()
	if !ready && !busy {
		ready = reconcileNativeContainers(a.ctx, a.cfg.AgentID) == nil
		a.mu.Lock()
		a.nativeReady = ready
		a.mu.Unlock()
	}
	nativeAvailable := ready && probeNativeContainer(a.ctx) == nil

	a.mu.Lock()
	if a.ctx.Err() != nil || a.configRevision != revision {
		a.mu.Unlock()
		return
	}
	if probeErr != nil && !a.hintShown {
		printLLMHint(models)
		a.hintShown = true
	}
	if probeErr == nil {
		a.hintShown = false
	}
	switch {
	case probeErr != nil:
		setStatus(statusNoLLM)
	case has || hasChat:
		setStatus(statusConnected)
	default:
		setStatus(statusNoVisionModel)
	}
	a.mu.Unlock()

	// Publication is admitted only after earlier writes finish. Config updates
	// use mu alone, so the reader and probe cancellation remain responsive.
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	a.mu.Lock()
	if a.ctx.Err() != nil || a.configRevision != revision {
		a.mu.Unlock()
		return
	}
	changed := !a.advertised || has != a.lastCap || hasChat != a.chatReady || nativeAvailable != a.nativeCap
	a.lastCap = has
	a.chatReady = hasChat
	a.chatProbed = chatInstalled
	a.bytesPerToken = bytesPerToken
	a.nativeCap = nativeAvailable
	a.advertised = true
	if a.probed != nil {
		close(a.probed)
		a.probed = nil
	}
	a.mu.Unlock()

	if !changed {
		return
	}
	frame := map[string]any{"type": "capabilities", "version": version}
	caps := []string{}
	if has {
		caps = []string{"llm.vision"}
	}
	if hasChat {
		caps = append(caps, "llm.chat")
		// A dispatcher needs the exact model and context cap to build a job.
		frame["chat"] = map[string]any{"model": a.settings.ChatModel, "contextTokens": a.settings.ChatContextTokens, "bytesPerToken": bytesPerToken}
	}
	if nativeAvailable {
		caps = append(caps,
			"shape.native.v1", "shape.assembly.v1", "shape.pcb-fit.v1",
			"shape.assembly.occupancy.v1", "shape.assembly.configured.v1",
		)
	}
	frame["capabilities"] = caps
	log.Printf("advertising capabilities: %v", caps)
	a.sendLocked(frame)
}

func (a *agent) cancelJob(jobID string) {
	a.mu.Lock()
	cancel := a.jobs[jobID]
	if cancel != nil {
		cancel()
	}
	a.mu.Unlock()
	if cancel != nil {
		log.Printf("cancelling assigned job")
	}
}

// Home shows a failed photo job's error as is, so each code carries fixed text.
const (
	visionInvalidRequest   = "VISION_INVALID_REQUEST: the photo request was malformed"
	visionModelUnavailable = "VISION_MODEL_UNAVAILABLE: install or load a compatible vision model on the paired computer, then try again"
	visionCancelled        = "VISION_CANCELLED: the photo request was stopped"
)

// visionRefusal says why a photo job cannot take the slot, or "". Requires mu.
func (a *agent) visionRefusal(p *VisionPayload) string {
	switch {
	case !a.lastCap || !slices.Contains(a.visionModels, p.Model):
		return visionModelUnavailable
	case a.busy:
		return "agent busy: one job at a time"
	}
	return ""
}

// holdVision keeps a photo job that arrived before this connection's first
// advertisement. On reconnect the backend assigns queued photos from the stored
// llm.vision before it sends config, and a refusal would fail them for good.
// The job stays cancellable and unaccepted. Requires mu; releases it.
func (a *agent) holdVision(jobID string, p *VisionPayload) {
	if a.probed == nil {
		a.probed = make(chan struct{})
	}
	probed := a.probed
	jctx, cancel := context.WithCancel(a.ctx)
	a.jobs[jobID] = cancel
	a.mu.Unlock()
	a.launchJob(func() {
		select {
		case <-probed:
		case <-jctx.Done():
		}
		a.mu.Lock()
		refusal := a.visionRefusal(p)
		if jctx.Err() != nil {
			refusal = visionCancelled
		}
		if refusal != "" {
			delete(a.jobs, jobID)
			a.mu.Unlock()
			cancel()
			a.send(resultFrame(jobID, nil, refusal))
			return
		}
		a.busy, a.visionJobID = true, jobID
		a.mu.Unlock()
		a.executeJob(jobID, p, nil, jctx, cancel)
	})
}

// runJob admits vision and chat to the same cancellable slot before returning
// to the read loop, so an immediately following job.cancel cannot miss the job.
func (a *agent) runJob(jobID string, p *VisionPayload, chatJob *chatAssignment) {
	a.mu.Lock()
	if chatJob == nil && !a.advertised {
		a.holdVision(jobID, p)
		return
	}
	if chatJob == nil {
		if refusal := a.visionRefusal(p); refusal != "" {
			a.mu.Unlock()
			a.send(resultFrame(jobID, nil, refusal))
			return
		}
	}
	if chatJob != nil && !a.advertised {
		// The backend restores llm.chat on reconnect, before this connection's
		// tool probe (up to chatTimeout) has answered.
		a.mu.Unlock()
		a.send(resultFrame(jobID, nil, "CHAT_PROBE_PENDING: the companion is still checking its local model; try again in a minute"))
		return
	}
	if chatJob != nil && !a.chatReady {
		a.mu.Unlock()
		a.send(resultFrame(jobID, nil, "CHAT_MODEL_UNAVAILABLE: configure and verify the selected local model first"))
		return
	}
	if chatJob != nil {
		if message := claimChatJob(a.cfg, jobID, a.busy); message != "" {
			a.mu.Unlock()
			a.send(resultFrame(jobID, nil, message))
			return
		}
	}
	if a.busy {
		a.mu.Unlock()
		a.send(resultFrame(jobID, nil, "agent busy: one job at a time"))
		return
	}
	a.busy = true
	jctx, cancel := context.WithCancel(a.ctx)
	a.jobs[jobID] = cancel
	if chatJob == nil {
		a.visionJobID = jobID
	}
	a.mu.Unlock()
	a.launchJob(func() { a.executeJob(jobID, p, chatJob, jctx, cancel) })
}

func (a *agent) executeJob(jobID string, p *VisionPayload, chatJob *chatAssignment, jctx context.Context, cancel context.CancelFunc) {
	var finished sync.Once
	var terminalErr error
	finish := func(doneCtx context.Context) error {
		finished.Do(func() {
			a.mu.Lock()
			terminalErr = doneCtx.Err()
			cancel()
			a.busy = false
			delete(a.jobs, jobID)
			a.visionJobID = ""
			a.mu.Unlock()
		})
		return terminalErr
	}
	defer finish(jctx)

	a.send(map[string]any{"type": "job.accept", "jobId": jobID})
	if chatJob != nil {
		limit := min(time.Until(chatJob.ExpiresAt), chatTimeout)
		ctx, stop := context.WithTimeout(jctx, limit)
		defer stop()
		installed, err := probeModelsAt(ctx, strings.TrimRight(a.settings.BackendURL, "/"), localChatHTTP)
		var result json.RawMessage
		if err != nil || !slices.Contains(installed, chatJob.Payload.Model) {
			err = errors.New("CHAT_MODEL_UNAVAILABLE: selected model is no longer installed")
		} else {
			result, err = a.runLocalChat(ctx, chatJob.Payload)
		}
		// Completion and job.cancel share the same transition under a.mu.
		terminalErr := finish(ctx)
		if errors.Is(terminalErr, context.Canceled) {
			err = errors.New("CHAT_CANCELLED: request cancelled")
		}
		if errors.Is(terminalErr, context.DeadlineExceeded) {
			// The device took the job; its model ran out of time. The backend's
			// CHAT_EXPIRED means the job was never picked up.
			err = fmt.Errorf("CHAT_LOCAL_TIMEOUT: the local model did not finish within %d s", int(limit.Round(time.Second)/time.Second))
		}
		if err != nil {
			a.send(resultFrame(jobID, nil, err.Error()))
		} else {
			a.send(resultFrame(jobID, result, ""))
		}
		return
	}
	ctx, stop := context.WithTimeout(jctx, chatTimeout)
	defer stop()
	a.mu.Lock()
	acceptable := a.visionModels
	a.mu.Unlock()
	installed, probeErr := probeModels(ctx)
	var result json.RawMessage
	var err error
	if probeErr != nil || !slices.Contains(acceptable, p.Model) || !hasVisionModel(installed, acceptable) {
		err = errors.New(visionModelUnavailable)
	} else {
		p.Model = pickModel(p.Model, installed, acceptable)
		result, err = doVision(ctx, p)
	}
	// Serialize completion with job.cancel just as for tool chat. Never
	// return raw provider or download errors in a result frame or a log.
	switch finish(ctx) {
	case context.Canceled:
		err = errors.New(visionCancelled)
	case context.DeadlineExceeded:
		err = fmt.Errorf("VISION_LOCAL_TIMEOUT: the local model did not finish within %d s", int(chatTimeout/time.Second))
	}
	if err != nil {
		a.send(resultFrame(jobID, nil, err.Error()))
		return
	}
	a.send(resultFrame(jobID, result, ""))
}

// doVision downloads the payload images and runs them through Ollama.
func doVision(ctx context.Context, p *VisionPayload) (json.RawMessage, error) {
	if p == nil {
		return nil, errors.New("assignment had no payload")
	}
	images := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		b, err := download(ctx, f.URL)
		if err != nil {
			return nil, errors.New("VISION_IMAGE_UNAVAILABLE: the photo could not be downloaded")
		}
		img := toOllamaImage(b)
		uri := "data:" + http.DetectContentType(img) + ";base64," + base64.StdEncoding.EncodeToString(img)
		images = append(images, uri)
	}
	return chat(ctx, p.Model, p.Prompt, images, p.ResponseSchema)
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := visionHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %s", resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// Register before scheduling so a disconnected reader can safely join every job.
func (a *agent) launchJob(run func()) { a.jobsWG.Add(1); go func() { defer a.jobsWG.Done(); run() }() }
