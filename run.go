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
	// A removed pairing ends the loop. Exiting would only make a service manager
	// restart the agent and ask again every few seconds.
	<-ctx.Done()
}

// connectLoop serves and reconnects with jittered backoff, broadcasting status
// as the connection state changes, until ctx is cancelled. The GUI cancels ctx
// (via supervisor.stop) to disconnect live; headless passes a background ctx.
// It also returns when the pairing is gone, and leaves the saved config alone.
func connectLoop(ctx context.Context, cfg Config) {
	desk := deskFor(cfg)
	jobSlot.Lock()
	jobSlot.desk = desk
	jobSlot.Unlock()
	defer func() {
		desk.close()
		jobSlot.Lock()
		if jobSlot.desk == desk {
			jobSlot.desk = nil
		}
		jobSlot.Unlock()
	}()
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
		var refusal protocolRefusal
		if connected && !errors.As(err, &refusal) && !slices.Contains(keepBackoff, closeStatus) {
			backoff = backoffMin
		}
		// Close reasons and transport errors can quote server text and addresses.
		switch {
		case closeStatus != -1:
			log.Printf("connection ended: close status %d", closeStatus)
		case connected && refusal != "":
			log.Printf("connection ended: %v", refusal)
		case connected:
			log.Printf("connection ended: connection lost")
		case err != nil:
			log.Printf("connection ended: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		// An older Backend also closes with 4401 after a passing fault. Only one that
		// has opened a leased session keeps 1011 for that and means this code.
		if closeStatus == closePairingGone && desk.isLeased() {
			log.Printf("this pairing was removed: pair this computer again, then restart the agent")
			setStatus(statusPairingGone)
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

	desk     *leaseDesk      // leased jobs of this pairing; nil only in tests
	leased   bool            // this connection has a leased session; its jobs are the desk's
	routed   bool            // the first frame has chosen the protocol; read loop only
	refused  protocolRefusal // why this side ended the connection; read loop only
	lifetime *time.Timer     // closes the connection when its session runs out; read loop only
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

// pairingKey names one exact pairing without keeping its token.
func pairingKey(cfg Config) [32]byte {
	return sha256.Sum256([]byte(cfg.APIURL + "\x00" + cfg.AgentID + "\x00" + cfg.AgentToken))
}

func claimChatJob(cfg Config, jobID string, busy bool) string {
	key := chatReplayKey{profile: pairingKey(cfg), jobID: jobID}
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

	// The transport header only says that this companion can take leases. The first
	// frame of the server chooses, so an older installation is served as before.
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: apiHTTP,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + cfg.AgentToken}, "X-DTX-Transport": {"1"}},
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

	desk := deskFor(cfg)
	desk.begin(parent)
	// Recovery removes every container of this pairing, also that of a leased job
	// which is still running from the last connection.
	var recoveryErr error
	if !desk.running() {
		if recoveryErr = reconcileNativeContainers(ctx, cfg.AgentID); recoveryErr == nil {
			desk.setUnclean(false)
		}
	}
	if recoveryErr != nil {
		log.Printf("native recovery unavailable: %v", recoveryErr)
	}
	a := &agent{desk: desk, nativeReady: recoveryErr == nil, cfg: cfg, conn: conn, ctx: ctx, settings: loadLLMSettings(), jobs: map[string]context.CancelFunc{}, probeRequested: make(chan struct{}, 1)}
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
	defer func() {
		if a.lifetime != nil {
			a.lifetime.Stop()
		}
		desk.detach(a)
	}()
	a.launchJob(a.reprobeLoop)

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if a.refused != "" {
				return true, a.refused
			}
			switch websocket.CloseStatus(err) {
			case closePairingGone, closeSessionEnded:
				desk.abandon()
			}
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
	if a.dispatchLeased(data) {
		return
	}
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
	a.requestProbe()
}

func (a *agent) requestProbe() {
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
	if !a.configured || a.busy || a.desk.holding() {
		a.mu.Unlock()
		return // wait for the server's config frame before deciding
	}
	if a.desk.isUnclean() {
		a.nativeReady = false // a leased Shape job left something behind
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
	busy := a.busy || a.desk.holding() // a job may have started since the check above
	a.mu.Unlock()
	if !ready && !busy {
		ready = reconcileNativeContainers(a.ctx, a.cfg.AgentID) == nil
		if ready {
			a.desk.setUnclean(false)
		}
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
	first := !a.advertised
	changed := first || has != a.lastCap || hasChat != a.chatReady || nativeAvailable != a.nativeCap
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

	if changed {
		a.sendCapabilities(first)
	}
}

// sendCapabilities requires writeMu. The first frame of a leased connection also
// says which job survived the last one; nothing is assigned before it.
func (a *agent) sendCapabilities(first bool) {
	frame := map[string]any{"type": "capabilities", "version": version}
	caps := []string{}
	a.mu.Lock()
	leased := a.leased
	if a.lastCap {
		caps = []string{"llm.vision"}
	}
	if a.chatReady {
		caps = append(caps, "llm.chat")
		// A dispatcher needs the exact model and context cap to build a job.
		frame["chat"] = map[string]any{"model": a.settings.ChatModel, "contextTokens": a.settings.ChatContextTokens, "bytesPerToken": a.bytesPerToken}
	}
	if a.nativeCap {
		caps = append(caps, "shape.native.v1")
		// Assemblies and PCB fits read other documents, which no lease covers yet.
		if !leased {
			caps = append(caps, "shape.assembly.v1", "shape.pcb-fit.v1", "shape.assembly.occupancy.v1", "shape.assembly.configured.v1")
		}
	}
	a.mu.Unlock()
	frame["capabilities"] = caps
	if leased && first {
		frame["leases"] = a.desk.attach(a)
	}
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
		result, err := a.answerChat(ctx, chatJob.Payload)
		// Completion and job.cancel share the same transition under a.mu.
		terminalErr := finish(ctx)
		if errors.Is(terminalErr, context.Canceled) {
			err = errors.New("CHAT_CANCELLED: request cancelled")
		}
		if errors.Is(terminalErr, context.DeadlineExceeded) {
			// The device took the job; its model ran out of time. The backend's
			// CHAT_EXPIRED means the job was never picked up.
			err = localTimeout("CHAT_LOCAL_TIMEOUT", limit)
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
	result, err := a.answerPhoto(ctx, p, func(f VisionFile) ([]byte, error) {
		b, err := download(ctx, f.URL)
		if err != nil {
			return nil, errPhotoRead
		}
		// The model server decides about a type this companion cannot measure.
		if _, err := checkPhoto(b, legacyPhoto); err == errPhotoLimit {
			return nil, err
		}
		return b, nil
	})
	// Serialize completion with job.cancel just as for tool chat. Never
	// return raw provider or download errors in a result frame or a log.
	switch finish(ctx) {
	case context.Canceled:
		err = errors.New(visionCancelled)
	case context.DeadlineExceeded:
		err = localTimeout("VISION_LOCAL_TIMEOUT", chatTimeout)
	}
	if err != nil {
		a.send(resultFrame(jobID, nil, err.Error()))
		return
	}
	a.send(resultFrame(jobID, result, ""))
}

func localTimeout(code string, limit time.Duration) error {
	return fmt.Errorf("%s: the local model did not finish within %d s", code, int(limit.Round(time.Second)/time.Second))
}

// answerChat runs one chat round on the selected model, if it is still installed.
func (a *agent) answerChat(ctx context.Context, p chatPayload) (json.RawMessage, error) {
	installed, err := probeModelsAt(ctx, strings.TrimRight(a.settings.BackendURL, "/"), localChatHTTP)
	if err != nil || !slices.Contains(installed, p.Model) {
		return nil, errors.New("CHAT_MODEL_UNAVAILABLE: selected model is no longer installed")
	}
	return a.runLocalChat(ctx, p)
}

// answerPhoto reads one photo with an acceptable installed model.
func (a *agent) answerPhoto(ctx context.Context, p *VisionPayload, load func(VisionFile) ([]byte, error)) (json.RawMessage, error) {
	a.mu.Lock()
	acceptable := a.visionModels
	a.mu.Unlock()
	installed, err := probeModels(ctx)
	if err != nil || !slices.Contains(acceptable, p.Model) || !hasVisionModel(installed, acceptable) {
		return nil, errors.New(visionModelUnavailable)
	}
	p.Model = pickModel(p.Model, installed, acceptable)
	return doVision(ctx, p, load)
}

// doVision loads the payload images and runs them through Ollama.
func doVision(ctx context.Context, p *VisionPayload, load func(VisionFile) ([]byte, error)) (json.RawMessage, error) {
	images := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		b, err := load(f)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err // do not decode for a job that has ended
		}
		img := toOllamaImage(b)
		if len(img) > maxModelImage {
			return nil, errPhotoLimit
		}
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
	resp, err := apiHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > int64(legacyPhoto.bytes) {
		return nil, fmt.Errorf("status %s or a photo over the limit", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, int64(legacyPhoto.bytes)+1)) // checkPhoto refuses the extra byte
}

// Register before scheduling so a disconnected reader can safely join every job.
func (a *agent) launchJob(run func()) { a.jobsWG.Add(1); go func() { defer a.jobsWG.Done(); run() }() }
