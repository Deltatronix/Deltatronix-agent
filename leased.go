package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The leased job protocol (#581). docs/leased-compute.md describes the wire.
//
// One leaseDesk belongs to one pairing and outlives its connections. It holds at
// most one job, and everything the companion says about that job names its lease.
// A job stops when Backend ends it or when its time runs out here, and from then
// on nothing it produced leaves this computer.

const (
	closePairingGone  = websocket.StatusCode(4401)
	closeSessionEnded = websocket.StatusCode(4409)

	// Ceilings on what a frame can grant. Backend uses 75 s, 30 s and 300 s.
	maxSessionTime = 5 * time.Minute
	maxLeaseTime   = time.Minute
	maxRunTime     = 10 * time.Minute

	maxResultFrame = 280 << 10
	renewEvery     = 10 * time.Second
	refusalTime    = 30 * time.Second // how long a refusal waits for its receipt
)

// drainWait bounds the wait for the last job to stop. A var so a test need not wait.
var drainWait = 10 * time.Second

// keepBackoff lists the closes after which an immediate retry cannot help.
var keepBackoff = []websocket.StatusCode{
	closePairingGone,
	4403, // the upgrade named an origin
	closeSessionEnded,
	4426, // the installation switched its protocol
	websocket.StatusPolicyViolation,
	websocket.StatusInternalError, // 1011: Backend could not check the pairing
}

var (
	leaseIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	// Backend shows the text of a failure to a person. Only fixed text has a code.
	codedError = regexp.MustCompile(`^[A-Z][A-Z0-9_]+(: |$)`)

	errLeaseInvalid   = errors.New("COMPUTE_INVALID_ASSIGNMENT: this companion cannot read the job; update the agent")
	errLeaseCancelled = errors.New("COMPUTE_CANCELLED: the job was stopped")
	errLeaseFailed    = errors.New("COMPUTE_FAILED: the paired computer could not finish the job")
	errRunLimit       = errors.New("COMPUTE_RUN_LIMIT: the job ran out of time on the paired computer")
	errResultLimit    = errors.New("COMPUTE_RESULT_LIMIT: the result is too large")
	errJobRepeated    = errors.New("COMPUTE_DUPLICATE_JOB: this computer already ran this job")
	// The only failure that says the run never started, so Backend may repeat it.
	errDeviceBusy = errors.New("COMPUTE_DEVICE_BUSY: the paired computer is still busy")
)

// protocolRefusal is why this side ended a connection.
type protocolRefusal string

func (p protocolRefusal) Error() string { return string(p) }

type leasedFrame struct {
	Type         string          `json:"type"`
	JobID        string          `json:"jobId"`
	LeaseID      string          `json:"leaseId"`
	ExpiresIn    int64           `json:"expiresIn"`
	Status       string          `json:"status"`
	RetryIn      int64           `json:"retryIn"`
	VisionModels []string        `json:"visionModels"`
	Session      json.RawMessage `json:"session"`
	Limits       struct {
		ResultFrameBytes int   `json:"resultFrameBytes"`
		RenewEvery       int64 `json:"renewEvery"`
	} `json:"limits"`
}

type leasedAssignment struct {
	Type      string          `json:"type"`
	JobID     string          `json:"jobId"`
	JobType   string          `json:"jobType"`
	LeaseID   string          `json:"leaseId"`
	Attempt   int             `json:"attempt"`
	ExpiresIn int64           `json:"expiresIn"`
	RunFor    int64           `json:"runFor"`
	Payload   json.RawMessage `json:"payload"`
}

type heldLease struct {
	JobID   string `json:"jobId"`
	LeaseID string `json:"leaseId"`
}

type leasedWork func(ctx context.Context, j *leasedJob) (json.RawMessage, error)

// leasedJob is one run under one lease. The desk's mutex guards every field that
// changes.
type leasedJob struct {
	id, lease string
	ctx       context.Context
	stop      context.CancelFunc
	runUntil  time.Time
	nudge     chan struct{} // tells keep that something changed

	until     time.Time // the end of the lease
	started   bool
	accepted  bool            // Backend answered the accept
	session   string          // the connection on which Backend last confirmed the lease
	cancelled bool            // Backend ended it and waits for a last frame
	lost      bool            // its time ran out here, or another job replaced it
	stopped   bool            // the run has stopped and cleaned up
	final     json.RawMessage // the exact last frame, kept until its receipt
	sent      bool            // final went out on this connection
	again     time.Time       // when Backend wants to see final once more
	settled   bool            // final has its receipt
}

func (j *leasedJob) wake() {
	select {
	case j.nudge <- struct{}{}:
	default:
	}
}

type leaseDesk struct {
	cfg Config
	wg  sync.WaitGroup // both goroutines of every job

	mu           sync.Mutex // after agent.mu, never before it
	parent       context.Context
	leased       bool // this pairing had a session once
	recorded     bool // and the saved config says so
	conn         *agent
	last         *agent // the connection before conn, for what it had verified
	session      string
	sessionUntil time.Time
	renewEvery   time.Duration
	frameBytes   int
	job          *leasedJob
	runs         int           // runs that have not stopped, replaced ones included
	unclean      bool          // a Shape run left a container or files behind
	changed      chan struct{} // closed and replaced when a lease, connection or run changes
}

// Desks live as long as the process, like chatReplay, one for each exact pairing.
var leaseDesks = struct {
	sync.Mutex
	m map[[32]byte]*leaseDesk
}{m: map[[32]byte]*leaseDesk{}}

func deskFor(cfg Config) *leaseDesk {
	leaseDesks.Lock()
	defer leaseDesks.Unlock()
	d := leaseDesks.m[pairingKey(cfg)]
	if d == nil {
		d = &leaseDesk{cfg: cfg, leased: cfg.Leased, recorded: cfg.Leased, changed: make(chan struct{})}
		leaseDesks.m[pairingKey(cfg)] = d
	}
	return d
}

// passed asks both clocks: the monotonic one can stop while a laptop sleeps, and
// the wall clock can be set back.
func passed(t time.Time) bool {
	now := time.Now()
	return !now.Before(t) || !now.Round(0).Before(t.Round(0))
}

func atMost(ms int64, most time.Duration) time.Duration {
	return time.Duration(min(max(ms, 0), most.Milliseconds())) * time.Millisecond
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// --- Connection ------------------------------------------------------------

func (a *agent) refuseConnection(why protocolRefusal) {
	a.refused = why
	a.conn.CloseNow()
}

// dispatchLeased owns every frame of a leased connection. It returns false for
// one that uses the older protocol, which only the first frame decides.
func (a *agent) dispatchLeased(data []byte) bool {
	if a.desk == nil {
		return false
	}
	if a.refused != "" {
		return true
	}
	var f leasedFrame
	err := json.Unmarshal(data, &f)
	offered := f.Type == "config" && f.Session != nil
	if !a.leased {
		first := !a.routed
		a.routed = true
		switch {
		case offered && first && err == nil:
			a.openSession(f)
		case offered:
			a.refuseConnection("the server offered an unreadable or late session")
		case a.desk.isLeased():
			a.refuseConnection("the server offered the older job protocol, which this pairing no longer uses")
		default:
			return false
		}
		return true
	}
	if err != nil {
		log.Printf("bad compute frame")
		return true
	}
	if strings.HasPrefix(f.Type, "job.") && (!nativeIDPattern.MatchString(f.JobID) || !leaseIDPattern.MatchString(f.LeaseID)) {
		log.Printf("ignoring a job frame without a lease")
		return true
	}
	switch f.Type {
	case "config":
		a.refuseConnection("the server changed the session of an open connection")
	case "session":
		a.extendSession(f.ExpiresIn)
	case "job.assign":
		a.desk.assign(a, f.LeaseID, f.JobID, data)
	case "job.lease":
		a.desk.confirm(f)
	case "job.cancel":
		a.desk.cancel(a, f)
	case "job.receipt":
		a.desk.receipt(f)
	default:
		log.Printf("ignoring unknown compute frame")
	}
	return true
}

func (a *agent) openSession(f leasedFrame) {
	var s struct {
		ID        string `json:"id"`
		ExpiresIn int64  `json:"expiresIn"`
	}
	if json.Unmarshal(f.Session, &s) != nil || !leaseIDPattern.MatchString(s.ID) || s.ExpiresIn <= 0 {
		a.refuseConnection("the server offered an invalid session")
		return
	}
	lasts := atMost(s.ExpiresIn, maxSessionTime)
	if err := a.desk.open(s.ID, lasts, f); err != nil {
		// Without the note a restart could fall back to the older protocol.
		a.refuseConnection(`the leased protocol cannot be noted in config.json: make the file writable or add "leased": true`)
		return
	}
	a.lifetime = time.AfterFunc(lasts, func() {
		log.Printf("the session ran out without a sign of the server")
		a.conn.CloseNow()
	})
	a.mu.Lock()
	a.leased = true
	a.visionModels = f.VisionModels
	a.configRevision++
	a.configured = true
	a.mu.Unlock()
	// No Pack runner: no strict route serves Pack jobs.
	if a.desk.holding() {
		a.resume()
	}
	a.requestProbe()
}

func (a *agent) extendSession(ms int64) {
	if ms <= 0 {
		a.conn.CloseNow()
		return
	}
	lasts := atMost(ms, maxSessionTime)
	a.desk.extend(lasts)
	a.lifetime.Reset(lasts)
}

// resume answers config at once with what the last connection had verified. A
// lease that still runs ends within seconds, and probing a model can take longer.
func (a *agent) resume() {
	last := a.desk.previous()
	if last == nil {
		return
	}
	last.mu.Lock()
	vision := last.lastCap && slices.Equal(last.visionModels, a.visionModels)
	chat, probed, ratio, native := last.chatReady, last.chatProbed, last.bytesPerToken, last.nativeCap
	last.mu.Unlock()
	a.mu.Lock()
	a.lastCap, a.chatReady, a.chatProbed, a.bytesPerToken = vision, chat, probed, ratio
	a.nativeCap = native && a.nativeReady && !a.desk.isUnclean()
	a.advertised = true
	a.mu.Unlock()
	a.writeMu.Lock()
	a.sendCapabilities(true)
	a.writeMu.Unlock()
	a.desk.speakCurrent()
}

// --- Desk ------------------------------------------------------------------

func (d *leaseDesk) begin(parent context.Context) {
	d.mu.Lock()
	d.parent = parent
	d.mu.Unlock()
}

func (d *leaseDesk) isLeased() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.leased
}

// holding reports a job that is not settled yet, connected or not, or a run that
// has not stopped although its job is gone.
func (d *leaseDesk) holding() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.job != nil || d.runs > 0
}

func (d *leaseDesk) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runs > 0
}

func (d *leaseDesk) previous() *agent {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last
}

// setUnclean notes that a Shape run left something behind. Only a recovery that
// succeeded clears the note, and no Shape job runs before that.
func (d *leaseDesk) setUnclean(unclean bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.unclean = unclean
	d.mu.Unlock()
}

func (d *leaseDesk) isUnclean() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.unclean
}

// changedLocked wakes everyone who waits for a confirmed lease or a stopped run.
func (d *leaseDesk) changedLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *leaseDesk) open(session string, lasts time.Duration, f leasedFrame) error {
	d.mu.Lock()
	d.leased = true
	recorded := d.recorded
	d.mu.Unlock()
	if !recorded {
		if err := recordLeased(d.cfg); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.recorded = true
	d.lapseLocked(d.job) // the old session may have ended before this one began
	d.session, d.sessionUntil = session, time.Now().Add(lasts)
	d.renewEvery = renewEvery
	if every := atMost(f.Limits.RenewEvery, renewEvery); every >= 100*time.Millisecond {
		d.renewEvery = every
	}
	d.frameBytes = maxResultFrame
	if n := f.Limits.ResultFrameBytes; n > 0 && n < maxResultFrame {
		d.frameBytes = n
	}
	return nil
}

func (d *leaseDesk) extend(lasts time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lapseLocked(d.job)
	d.sessionUntil = time.Now().Add(lasts)
}

// attach makes a the live connection and lists what it still holds. The caller
// owns a.writeMu, so no frame of a job can pass the capabilities frame.
func (d *leaseDesk) attach(a *agent) []heldLease {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conn = a
	held := []heldLease{}
	if j := d.job; j != nil {
		d.lapseLocked(j)
		j.sent = false
		if !j.lost && !j.cancelled {
			held = append(held, heldLease{j.id, j.lease})
		}
	}
	return held
}

func (d *leaseDesk) detach(a *agent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != a {
		return
	}
	d.conn, d.last = nil, a
	if d.job != nil {
		d.job.session = ""
	}
	d.changedLocked()
}

// abandon stops the job without a word: its session or its pairing is gone.
func (d *leaseDesk) abandon() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.job != nil {
		d.loseLocked(d.job)
	}
}

func (d *leaseDesk) close() {
	d.abandon()
	d.wg.Wait()
}

func (d *leaseDesk) loseLocked(j *leasedJob) {
	j.lost = true
	j.stop()
	j.wake()
}

func (d *leaseDesk) lapseLocked(j *leasedJob) {
	if j != nil && !j.lost && (passed(j.until) || passed(d.sessionUntil)) {
		log.Printf("a job lease ran out")
		d.loseLocked(j)
	}
}

// --- Job -------------------------------------------------------------------

// assign takes one job. Backend gives a device one job at a time, so an earlier
// one that is still here has no lease any more and stops first.
func (d *leaseDesk) assign(a *agent, leaseID, jobID string, data []byte) {
	arrived := time.Now()
	claimed := claimChatJob(a.cfg, "lease "+leaseID, false)
	if strings.HasPrefix(claimed, "CHAT_DUPLICATE_JOB") {
		log.Printf("ignoring a repeated lease")
		return
	}
	var f leasedAssignment
	var work leasedWork
	refusal := errLeaseInvalid
	if claimed != "" {
		refusal = errors.New(claimed)
	} else if decodeChatJSON(data, &f) == nil && f.ExpiresIn > 0 && f.RunFor > 0 && f.Attempt > 0 {
		work, refusal = a.leasedWork(f)
	}
	lease, run := atMost(f.ExpiresIn, maxLeaseTime), atMost(f.RunFor, maxRunTime)
	if refusal != nil {
		lease, run = refusalTime, refusalTime
	}
	j := &leasedJob{id: jobID, lease: leaseID, runUntil: arrived.Add(run), nudge: make(chan struct{}, 1)}
	j.until = earlier(arrived.Add(lease), j.runUntil)

	a.mu.Lock()
	if a.busy && refusal == nil {
		refusal = errDeviceBusy // an update is about to restart the agent
	}
	d.mu.Lock()
	// Stop a little early, so a slow model still leaves time to say so.
	j.ctx, j.stop = context.WithDeadline(d.parent, j.runUntil.Add(-min(run/10, 5*time.Second)))
	if d.job != nil {
		d.loseLocked(d.job)
	}
	d.job = j
	d.runs++
	d.wg.Add(2)
	d.mu.Unlock()
	a.mu.Unlock()
	go d.keep(j)
	go d.run(j, work, refusal)
}

// alone waits until no earlier run is left, also one that outlived a job which was
// refused because of it. False means that such a run still has not stopped.
func (d *leaseDesk) alone(ctx context.Context) bool {
	limit := time.NewTimer(drainWait)
	defer limit.Stop()
	for {
		d.mu.Lock()
		free, changed := d.runs == 1, d.changed
		d.mu.Unlock()
		if free {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return true // this job ended first, so its work never starts
		case <-limit.C:
			return false
		}
	}
}

func (d *leaseDesk) run(j *leasedJob, work leasedWork, refusal error) {
	defer d.wg.Done()
	if refusal == nil && !d.alone(j.ctx) {
		refusal = errDeviceBusy
	}
	if refusal != nil {
		d.finish(j, nil, refusal)
		return
	}
	d.mu.Lock()
	j.started = true
	d.mu.Unlock()
	d.speak(j)
	// Backend checks the login and the input once more when it answers the accept.
	// Nothing is read and no model runs before that.
	_, err := d.confirmed(j.ctx, j)
	var result json.RawMessage
	if err == nil {
		result, err = work(j.ctx, j)
	}
	d.finish(j, result, err)
}

func (d *leaseDesk) finish(j *leasedJob, result json.RawMessage, err error) {
	defer j.stop()
	if err != nil && !codedError.MatchString(err.Error()) {
		err = errLeaseFailed
		if errors.Is(j.ctx.Err(), context.DeadlineExceeded) {
			err = errRunLimit
		}
	}
	var frame json.RawMessage
	if err == nil {
		frame, err = json.Marshal(map[string]any{"type": "job.result", "jobId": j.id, "leaseId": j.lease, "ok": true, "result": result})
		if err != nil {
			err = errLeaseFailed
		}
	}
	d.mu.Lock()
	if err == nil && len(frame) > d.frameBytes {
		err = errResultLimit
	}
	if j.cancelled {
		err = errLeaseCancelled
	}
	if err != nil {
		frame = leasedFailure(j.id, j.lease, err)
	}
	if !j.lost || j.cancelled {
		j.final = frame
	}
	j.stopped = true
	d.runs--
	d.changedLocked()
	d.mu.Unlock()
	d.speak(j)
	j.wake()
}

func leasedFailure(jobID, leaseID string, err error) json.RawMessage {
	frame := map[string]any{"type": "job.result", "jobId": jobID, "leaseId": leaseID, "ok": false, "error": err.Error()}
	if err == errDeviceBusy {
		frame["retry"] = true
	}
	data, _ := json.Marshal(frame) // strings and booleans only
	return data
}

// keep renews the lease of one job until the job is settled or lost.
func (d *leaseDesk) keep(j *leasedJob) {
	defer d.wg.Done()
	d.mu.Lock()
	tick := time.NewTicker(d.renewEvery)
	d.mu.Unlock()
	defer tick.Stop()
	for {
		d.mu.Lock()
		d.lapseLocked(j)
		offer := !j.again.IsZero() && passed(j.again)
		if offer {
			j.again, j.sent = time.Time{}, false
		}
		next := earlier(j.until, d.sessionUntil)
		if !j.again.IsZero() {
			next = earlier(next, j.again)
		}
		wait := time.Until(next)
		if j.lost {
			wait = maxRunTime // only the end of the run is left
		}
		over := j.settled || (j.lost && j.stopped)
		var a *agent
		if over {
			if d.job == j {
				d.job = nil
			}
			if d.job == nil {
				a = d.conn
			}
		}
		d.mu.Unlock()
		if over {
			if a != nil {
				a.requestProbe() // probing pauses while a job is held or still stopping
			}
			return
		}
		if offer {
			d.speak(j)
		}
		alarm := time.NewTimer(wait)
		select {
		case <-tick.C:
			d.speak(j)
		case <-alarm.C:
		case <-j.nudge:
		}
		alarm.Stop()
	}
}

// speak says the one thing that is due for a job, if a connection is there.
func (d *leaseDesk) speak(j *leasedJob) {
	d.mu.Lock()
	d.lapseLocked(j)
	a := d.conn
	var frame any
	switch {
	case a == nil || j.settled:
	case j.final != nil && !j.sent && (!j.lost || j.cancelled):
		frame, j.sent = j.final, true
	case !j.started || j.lost || j.cancelled:
	case !j.accepted:
		frame = map[string]any{"type": "job.accept", "jobId": j.id, "leaseId": j.lease}
	default:
		// Also after the result, which counts only while the lease lives.
		frame = map[string]any{"type": "job.renew", "jobId": j.id, "leaseId": j.lease}
	}
	d.mu.Unlock()
	if frame != nil {
		a.send(frame)
	}
}

func (d *leaseDesk) speakCurrent() {
	d.mu.Lock()
	j := d.job
	d.mu.Unlock()
	if j != nil {
		d.speak(j)
	}
}

// currentLocked returns the held job a frame is about. A frame of any other
// lease changes nothing.
func (d *leaseDesk) currentLocked(f leasedFrame) *leasedJob {
	if j := d.job; j != nil && j.id == f.JobID && j.lease == f.LeaseID {
		return j
	}
	return nil
}

func (d *leaseDesk) confirm(f leasedFrame) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.currentLocked(f)
	d.lapseLocked(j)
	if j == nil || j.lost || j.cancelled {
		return
	}
	j.until = earlier(time.Now().Add(atMost(f.ExpiresIn, maxLeaseTime)), j.runUntil)
	j.accepted, j.session = true, d.session
	d.changedLocked()
	j.wake()
}

func (d *leaseDesk) cancel(a *agent, f leasedFrame) {
	d.mu.Lock()
	j := d.currentLocked(f)
	if j == nil {
		d.mu.Unlock()
		// Nothing runs for it here. The answer frees this device for its next job.
		a.send(leasedFailure(f.JobID, f.LeaseID, errLeaseCancelled))
		return
	}
	// A result that is already on its way stays the last word; its receipt decides.
	j.cancelled, j.sent = true, false
	stopped := j.stopped
	j.stop()
	d.mu.Unlock()
	if stopped {
		d.speak(j)
	}
}

func (d *leaseDesk) receipt(f leasedFrame) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.currentLocked(f)
	if j == nil || j.final == nil {
		return
	}
	switch f.Status {
	case "stored", "refused":
		j.settled, j.final = true, nil
	case "retry":
		j.again = time.Now().Add(max(atMost(f.RetryIn, refusalTime), 100*time.Millisecond))
	default:
		return
	}
	j.wake()
}

// confirmed waits until Backend has confirmed the lease on the live connection,
// and returns the session that a request for this job has to name.
func (d *leaseDesk) confirmed(ctx context.Context, j *leasedJob) (string, error) {
	for {
		d.mu.Lock()
		session, changed := j.session, d.changed
		d.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if session != "" {
			return session, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}
