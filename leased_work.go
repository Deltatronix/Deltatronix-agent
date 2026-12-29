package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// What a leased job does on this computer, and how its bytes move. Every request
// goes to the configured API and names the live session and the lease.

const (
	leasedPhotoRuns   = 2        // a lost photo run may repeat once, nothing else does
	leasedShapeResult = 200_000  // bytes of a Shape result, as the Backend counts them
	leasedAssetCount  = 256      // assets of one Part
	leasedGzipExtra   = 64 << 10 // what gzip can add to a document it cannot shrink
	leasedControl     = 4 << 10  // bytes of a JSON answer
	leasedManifest    = 64 << 10 // bytes of the runtime manifest
	leasedMaxChunk    = 8 << 20  // Backend asks for 4 MiB

	inputTime    = 70 * time.Second
	controlTime  = 40 * time.Second
	runtimeTime  = 250 * time.Second
	completeTime = 150 * time.Second // publishing an export can take two minutes
)

// retryPause doubles for each further try. A var so a test need not wait.
var retryPause = time.Second

var (
	errVisionRequest  = errors.New(visionInvalidRequest)
	errVisionModel    = errors.New(visionModelUnavailable)
	errChatRequest    = errors.New("CHAT_INVALID_REQUEST: the chat request was malformed")
	errChatModel      = errors.New("CHAT_MODEL_UNAVAILABLE: configure and verify the selected local model first")
	errShapeRequest   = errors.New("SHAPE_INVALID_REQUEST: this companion cannot run the Shape job; update the agent")
	errShapeDevice    = errors.New("SHAPE_UNAVAILABLE: the paired computer cannot run Shape jobs now")
	errShapeRuntime   = errors.New("SHAPE_RUNTIME_UNAVAILABLE: the Shape runtime could not be downloaded or verified")
	errShapeRun       = errors.New("SHAPE_RUN_FAILED: the Shape run failed on the paired computer")
	errShapeCleanup   = errors.New("SHAPE_CLEANUP_FAILED: the paired computer could not clean up after the Shape run")
	errInputRead      = errors.New("COMPUTE_INPUT_UNAVAILABLE: an input of the job could not be downloaded or verified")
	errExport         = errors.New("COMPUTE_OUTPUT_FAILED: the exported file could not be stored")
	errAnswerTooLarge = errors.New("the answer is over its limit")
)

// leasedWork checks an assignment before it is accepted. The error is fixed text.
func (a *agent) leasedWork(f leasedAssignment) (leasedWork, error) {
	runs := 1
	if f.JobType == "LLM_VISION" {
		runs = leasedPhotoRuns
	}
	if f.Attempt > runs {
		return nil, errLeaseInvalid
	}
	a.mu.Lock()
	models, vision, chat, ratio, native := a.visionModels, a.lastCap, a.chatReady, a.bytesPerToken, a.nativeCap && a.nativeReady && !a.desk.isUnclean()
	a.mu.Unlock()
	switch f.JobType {
	case "LLM_VISION":
		var w struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
			Files  []struct {
				Input     *int   `json:"input"`
				MediaType string `json:"mediaType"`
			} `json:"files"`
			ResponseSchema json.RawMessage `json:"responseSchema"`
		}
		if decodeChatJSON(f.Payload, &w) != nil || !validChatName(w.Model, 200) || w.Prompt == "" ||
			len(w.Files) != 1 || w.Files[0].Input == nil || *w.Files[0].Input < 0 || len(w.ResponseSchema) == 0 {
			return nil, errVisionRequest
		}
		if !vision || !slices.Contains(models, w.Model) {
			return nil, errVisionModel
		}
		p := &VisionPayload{Model: w.Model, Prompt: w.Prompt, Files: []VisionFile{{MediaType: w.Files[0].MediaType}}, ResponseSchema: w.ResponseSchema}
		return a.leasedPhoto(p, *w.Files[0].Input), nil
	case "LLM_CHAT_TOOLS":
		var p chatPayload
		if len(f.Payload) > maxChatBytes || decodeChatJSON(f.Payload, &p) != nil {
			return nil, errChatRequest
		}
		if !chat || !localChatSettings(a.settings) || p.Model != a.settings.ChatModel {
			return nil, errChatModel
		}
		if err := validateChatPayload(p, a.settings.ChatContextTokens, ratio); err != nil {
			return nil, err
		}
		return a.leasedChat(p), a.onlyOnce(f)
	case "SHAPE_NATIVE":
		var p nativePayload
		if json.Unmarshal(f.Payload, &p) != nil || validateLeasedPart(&p, f) != nil {
			return nil, errShapeRequest
		}
		if !native {
			return nil, errShapeDevice
		}
		return a.leasedPart(&p), a.onlyOnce(f)
	}
	return nil, errors.New("UNSUPPORTED_JOB_TYPE: update the agent")
}

// onlyOnce refuses a second lease for work that must not repeat: a chat answer
// can carry tool calls, and an export creates a file.
func (a *agent) onlyOnce(f leasedAssignment) error {
	if claimChatJob(a.cfg, "job "+f.JobID, false) != "" {
		return errJobRepeated
	}
	return nil
}

func (a *agent) leasedPhoto(p *VisionPayload, input int) leasedWork {
	return func(ctx context.Context, j *leasedJob) (json.RawMessage, error) {
		return a.withModelTime(ctx, "VISION_LOCAL_TIMEOUT", func(ctx context.Context) (json.RawMessage, error) {
			return a.answerPhoto(ctx, p, func(VisionFile) ([]byte, error) {
				ans, err := a.desk.input(ctx, j, input, int64(leasedPhoto.bytes))
				if err != nil {
					return nil, errPhotoRead
				}
				kind, err := checkPhoto(ans.body, leasedPhoto)
				if err != nil {
					return nil, err
				}
				if ans.header.Get("Content-Type") != kind {
					return nil, errPhotoFormat
				}
				return ans.body, nil
			})
		})
	}
}

func (a *agent) leasedChat(p chatPayload) leasedWork {
	return func(ctx context.Context, _ *leasedJob) (json.RawMessage, error) {
		return a.withModelTime(ctx, "CHAT_LOCAL_TIMEOUT", func(ctx context.Context) (json.RawMessage, error) {
			return a.answerChat(ctx, p)
		})
	}
}

// withModelTime gives a model the shorter of its own limit and the run's.
func (a *agent) withModelTime(ctx context.Context, code string, work func(context.Context) (json.RawMessage, error)) (json.RawMessage, error) {
	limit := chatTimeout
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end))
	}
	ctx, stop := context.WithTimeout(ctx, limit)
	defer stop()
	result, err := work(ctx)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, localTimeout(code, limit)
	}
	return result, err
}

// --- Bytes -----------------------------------------------------------------

type leasedAnswer struct {
	status int
	header http.Header
	body   []byte
}

func (ans *leasedAnswer) ok() bool {
	return ans != nil && (ans.status == http.StatusOK || ans.status == http.StatusCreated)
}

// call sends one request for a confirmed lease. It reads no more than limit bytes
// and nothing of a refusal.
func (d *leaseDesk) call(ctx context.Context, j *leasedJob, within time.Duration, method, path, contentType string, body []byte, limit int64) (session string, ans *leasedAnswer, err error) {
	session, err = d.confirmed(ctx, j)
	if err != nil {
		return "", nil, err
	}
	ctx, stop := context.WithTimeout(ctx, within)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, method, nativeAPIURL(d.cfg, "/compute/leases/"+j.lease+path), bytes.NewReader(body))
	if err != nil {
		return session, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.AgentToken)
	req.Header.Set("X-DTX-Device-Session", session)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := apiHTTP.Do(req)
	if err != nil {
		return session, nil, err
	}
	defer resp.Body.Close()
	ans = &leasedAnswer{status: resp.StatusCode, header: resp.Header}
	if !ans.ok() {
		return session, ans, nil
	}
	if resp.ContentLength > limit || resp.Header.Get("Content-Encoding") != "" {
		return session, nil, errAnswerTooLarge
	}
	ans.body, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return session, nil, err
	}
	if int64(len(ans.body)) > limit {
		return session, nil, errAnswerTooLarge
	}
	return session, ans, nil
}

// again waits and reports whether the same request may succeed now: the network
// broke, Backend was busy, or a new connection took over the lease meanwhile.
// Every other refusal is final. An answer allows one more try, a broken network
// three; Backend itself delivers a complete input at most twice.
func (d *leaseDesk) again(ctx context.Context, j *leasedJob, session string, ans *leasedAnswer, err error, try int) bool {
	most := 4
	if err == nil {
		d.mu.Lock()
		moved := j.session != session
		d.mu.Unlock()
		if !moved && ans.status != http.StatusTooManyRequests && ans.status < http.StatusInternalServerError {
			return false
		}
		most = 2
	}
	if errors.Is(err, errAnswerTooLarge) || try >= most {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(retryPause << (try - 1)):
		return true
	}
}

func (d *leaseDesk) fetch(ctx context.Context, j *leasedJob, path string, limit int64, within time.Duration) (*leasedAnswer, error) {
	for try := 1; ; try++ {
		session, ans, err := d.call(ctx, j, within, http.MethodGet, path, "", nil, limit)
		if err == nil && ans.ok() {
			return ans, nil
		}
		if !d.again(ctx, j, session, ans, err, try) {
			return nil, errInputRead
		}
	}
}

func (d *leaseDesk) input(ctx context.Context, j *leasedJob, index int, limit int64) (*leasedAnswer, error) {
	ans, err := d.fetch(ctx, j, "/inputs/"+strconv.Itoa(index), limit, inputTime)
	if err != nil {
		return nil, err
	}
	if len(ans.body) == 0 || ans.header.Get("X-DTX-Content-SHA256") != hashNative(ans.body) {
		return nil, errInputRead
	}
	return ans, nil
}

// --- Shape Parts -----------------------------------------------------------

// validateLeasedPart accepts the Part contract only, with inputs by position and
// the two runtime paths of this very lease.
func validateLeasedPart(p *nativePayload, f leasedAssignment) error {
	// The device's own clock judges the lease; see leasedJob.until.
	p.Lease.ExpiresAt = time.Now().Add(maxLeaseTime).UnixMilli()
	base := "/compute/leases/" + f.LeaseID + "/runtime/"
	var operation struct{ Kind, Format string }
	if p.ContractVersion != 1 || p.Lease.ID != f.LeaseID || p.Runtime.ManifestURL != base+"manifest" || p.Runtime.ArchiveURL != base+"archive" ||
		len(p.Assets) > leasedAssetCount || json.Unmarshal(p.Operation, &operation) != nil {
		return errShapeRequest
	}
	switch operation.Kind + "/" + operation.Format {
	case "regenerate/", "export/step", "export/stl":
	default:
		return errShapeRequest
	}
	for i, file := range append([]nativeFile{p.Document}, p.Assets...) {
		if file.URL != "" || file.Input == nil || *file.Input != i || file.Stored == nil {
			return errShapeRequest
		}
		if i == 0 && (file.Stored.Encoding != "gzip" || file.Stored.Size <= 0 || file.Stored.Size > 4<<20+leasedGzipExtra) ||
			i > 0 && (file.Stored.Encoding != "identity" || file.Stored.Size != file.Size) {
			return errShapeRequest
		}
	}
	return validateNativePayload(p)
}

func (a *agent) leasedPart(p *nativePayload) leasedWork {
	return func(ctx context.Context, j *leasedJob) (json.RawMessage, error) {
		d := a.desk
		done, clean, err := executeNative(ctx, a.cfg.AgentID, j.id, p, nativeTransfer{
			fetchTime: runtimeTime,
			runtime: func(ctx context.Context, dest string) error {
				if d.installRuntime(ctx, j, p.Runtime.ArtifactID, dest) != nil {
					return errShapeRuntime
				}
				return nil
			},
			input: func(ctx context.Context, f nativeFile, dest string) error {
				if d.stageInput(ctx, j, f, dest) != nil {
					return errInputRead
				}
				return nil
			},
			output: func(ctx context.Context, dir string, file, summary, receipt map[string]any) (map[string]any, error) {
				return d.export(ctx, j, p, dir, file, summary, receipt)
			},
		})
		if !clean {
			d.setUnclean(true)
			return nil, errShapeCleanup
		}
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, errRunLimit
			}
			// The native errors can quote the document or a path.
			if codedError.MatchString(err.Error()) {
				return nil, err
			}
			return nil, errShapeRun
		}
		return partResult(p, done.summary, done.receipt, done.output)
	}
}

// partResult encodes the same value to the same bytes, which the Backend compares
// when an export is reported a second time.
func partResult(p *nativePayload, summary, receipt map[string]any, output any) (json.RawMessage, error) {
	data, err := json.Marshal(nativeResult(p, summary, receipt, output))
	if err != nil {
		return nil, errShapeRun
	}
	if len(data) > leasedShapeResult {
		return nil, errResultLimit
	}
	return data, nil
}

func (d *leaseDesk) stageInput(ctx context.Context, j *leasedJob, f nativeFile, dest string) error {
	ans, err := d.input(ctx, j, *f.Input, f.Stored.Size)
	if err != nil {
		return err
	}
	data := ans.body
	if int64(len(data)) != f.Stored.Size {
		return errInputRead
	}
	if f.Stored.Encoding == "gzip" {
		if data, err = expand(data, f.Size); err != nil {
			return err
		}
	}
	if int64(len(data)) != f.Size || hashNative(data) != f.Hash {
		return errInputRead
	}
	return writeNativeInputFile(dest, data)
}

// expand stops one byte after size, whatever the compressed data claims.
func expand(data []byte, size int64) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return io.ReadAll(io.LimitReader(gz, size+1))
}

func (d *leaseDesk) installRuntime(ctx context.Context, j *leasedJob, artifactID, dest string) error {
	manifest, err := d.fetch(ctx, j, "/runtime/manifest", leasedManifest, controlTime)
	if err != nil {
		return err
	}
	m, err := signedNativeManifest(manifest.body, artifactID)
	if err != nil {
		return err
	}
	archive, err := keptArchive(m.Archive.SHA256, m.Archive.Size, func() ([]byte, error) {
		ans, err := d.fetch(ctx, j, "/runtime/archive", m.Archive.Size, runtimeTime)
		if err != nil {
			return nil, err
		}
		return ans.body, nil
	})
	if err != nil {
		return err
	}
	return unpackNativeRuntime(archive, m, dest)
}

// keptArchive returns the runtime archive, from this computer if its bytes still
// have the signed digest. It keeps one archive: 128 MiB for each release adds up.
func keptArchive(digest string, size int64, download func() ([]byte, error)) ([]byte, error) {
	valid := func(b []byte) bool { return int64(len(b)) == size && hashNative(b) == digest }
	dir, err := agentConfigDir()
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "shape-runtime")
	path := filepath.Join(dir, digest+".tgz")
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() == size {
		if b, err := os.ReadFile(path); err == nil && valid(b) {
			return b, nil
		}
	}
	b, err := download()
	if err != nil {
		return nil, err
	}
	if !valid(b) {
		return nil, errShapeRuntime
	}
	// A part written before a crash fails the digest and is downloaded again.
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o700), os.WriteFile(path, b, 0o600)); err != nil {
		log.Printf("the Shape runtime could not be kept for the next job")
	}
	return b, nil
}

// --- Export ----------------------------------------------------------------

// export stores the file of a Part in three steps: declare, send, complete. The
// last one publishes the file and finishes the job in one commit.
func (d *leaseDesk) export(ctx context.Context, j *leasedJob, p *nativePayload, dir string, file, summary, receipt map[string]any) (map[string]any, error) {
	var operation struct{ Format string }
	data, err := readNativeExport(dir, file)
	if err != nil || json.Unmarshal(p.Operation, &operation) != nil || file["format"] != operation.Format || len(data) == 0 {
		return nil, errShapeRun
	}
	declared := map[string]any{"hash": hashNative(data), "size": len(data), "format": operation.Format}
	id, err := d.upload(ctx, j, declared, data)
	if err != nil {
		return nil, err
	}
	output := map[string]any{"fileId": id, "hash": declared["hash"], "size": declared["size"], "format": declared["format"]}
	result, err := partResult(p, summary, receipt, output)
	if err != nil {
		return nil, err
	}
	return output, d.complete(ctx, j, result)
}

func (d *leaseDesk) upload(ctx context.Context, j *leasedJob, declared map[string]any, data []byte) (string, error) {
	body, _ := json.Marshal(declared) // strings and one number
	size := int64(len(data))
	for try := 1; ; try++ {
		// Repeating the declaration is safe, and says where a broken upload goes on.
		session, ans, err := d.call(ctx, j, controlTime, http.MethodPost, "/output", "application/json", body, leasedControl)
		if err == nil && ans.ok() {
			var up struct {
				OutputID   string `json:"outputId"`
				ChunkBytes int64  `json:"chunkBytes"`
				Received   int64  `json:"received"`
			}
			if json.Unmarshal(ans.body, &up) != nil || !nativeIDPattern.MatchString(up.OutputID) || up.ChunkBytes <= 0 || up.ChunkBytes > leasedMaxChunk ||
				up.Received < 0 || up.Received > size || (up.Received != size && up.Received%up.ChunkBytes != 0) {
				return "", errExport
			}
			at := up.Received
			for at < size {
				end := min(at+up.ChunkBytes, size)
				session, ans, err = d.call(ctx, j, controlTime, http.MethodPut, "/output/"+strconv.FormatInt(at, 10), "application/octet-stream", data[at:end], leasedControl)
				if err != nil || !ans.ok() {
					break
				}
				at = end
			}
			if at == size {
				return up.OutputID, nil
			}
		}
		if !d.again(ctx, j, session, ans, err, try) {
			return "", errExport
		}
	}
}

// complete repeats the same body until Backend has decided. The lease goes on
// being renewed meanwhile, and its end stops this too.
func (d *leaseDesk) complete(ctx context.Context, j *leasedJob, result json.RawMessage) error {
	body, err := json.Marshal(map[string]json.RawMessage{"result": result})
	if err != nil {
		return errExport
	}
	for try := 1; ; try++ {
		session, ans, err := d.call(ctx, j, completeTime, http.MethodPost, "/output/complete", "application/json", body, leasedControl)
		if err != nil || !ans.ok() {
			if !d.again(ctx, j, session, ans, err, try) {
				return errExport
			}
			continue
		}
		var receipt leasedFrame
		if json.Unmarshal(ans.body, &receipt) != nil {
			return errExport
		}
		switch receipt.Status {
		case "stored":
			return nil
		case "retry":
			try = 0 // an answer: only faults in a row count
			select {
			case <-ctx.Done():
				return errExport
			case <-time.After(max(atMost(receipt.RetryIn, refusalTime), 100*time.Millisecond)):
			}
		default:
			return errExport
		}
	}
}
