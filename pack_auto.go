package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/deltatronix/dtx-agent/internal/packruntime"
)

type packAutomaticApproval struct {
	packRunnerConfig
	CatalogVersion int    `json:"catalogVersion"`
	UserID         string `json:"userId"`
	PackID         string `json:"packId"`
}

func (a *agent) runAutomaticPack() {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	var approved packAutomaticApproval
	if err := readPackRunnerApproval("pack-runner-v2-auto.json", &approved); err != nil {
		if !os.IsNotExist(err) {
			log.Print("Automatic Pack runner profile unavailable")
		}
		return
	}
	if approved.CatalogVersion != structuredPackVersion || len(approved.ProjectIDs) != 1 ||
		!packHTTPID.MatchString(approved.UserID) || !packHTTPID.MatchString(approved.ProjectIDs[0]) || !packHTTPID.MatchString(approved.PackID) {
		log.Print("Automatic Pack runner scope unavailable")
		return
	}
	approvedAPI := ""
	if approved.APIURL == defaultAPI {
		approvedAPI = defaultAPI
	}
	base, err := packFixtureBase(a.cfg, approvedAPI)
	if err != nil {
		log.Print("Automatic Pack runner API unavailable")
		return
	}
	selection, err := verifyPackRunnerApproval(a.cfg, approved.packRunnerConfig, structuredPackVersion)
	if err != nil || !selection.verified.ReviewedPortableWorker() {
		log.Print("Automatic Pack runner release unavailable")
		return
	}
	control := newPairedPackHTTP(base, a.cfg.AgentToken, structuredPackVersion)
	defer control.client.CloseIdleConnections()
	for a.ctx.Err() == nil {
		var status packHTTPStatus
		if errors.As(a.runNextPackJob(control, approved, selection), &status) && status == http.StatusUnauthorized {
			log.Print("Automatic Pack runner pairing unavailable")
			return
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (a *agent) runNextPackJob(control pairedPackHTTP, approved packAutomaticApproval, selection *packRunnerSelection) error {
	a.mu.Lock()
	busy := a.busy
	a.mu.Unlock()
	if busy {
		return nil
	}
	data, err := control.request(a.ctx, http.MethodGet, "/next", "", nil, http.StatusOK, packHTTPMetadataBytes)
	if err != nil || data == nil {
		return err
	}
	var hint map[string]string
	if decodePackHTTP(data, &hint) != nil || len(hint) != 1 || !packHTTPID.MatchString(hint["jobId"]) {
		return errors.New("invalid Pack job hint")
	}
	jobID := hint["jobId"]
	a.mu.Lock()
	if a.busy || a.ctx.Err() != nil {
		a.mu.Unlock()
		return nil
	}
	a.busy = true
	ctx, cancel := context.WithCancel(a.ctx)
	a.jobs[jobID] = cancel
	a.mu.Unlock()
	defer func() {
		cancel()
		a.mu.Lock()
		delete(a.jobs, jobID)
		a.busy = false
		a.mu.Unlock()
	}()

	data, err = control.request(ctx, http.MethodGet, "/"+jobID+"/preflight", "", nil, http.StatusOK, packHTTPMetadataBytes)
	if err != nil {
		return err
	}
	admission, err := packruntime.DecodeStructuredJobAdmission(data)
	if err != nil {
		return err
	}
	policy := packHTTPPolicy{JobID: admission.JobID, Attempt: admission.Attempt, Input: admission.Input}
	if admission.JobID != jobID || admission.Attempt != 1 || admission.RuntimeID != selection.trust.ArtifactID ||
		policy.Input.UserID != approved.UserID || policy.Input.ProjectID != approved.ProjectIDs[0] || policy.Input.PackID != approved.PackID {
		return errors.New("Pack job exceeds automatic runner approval")
	}
	if err := validatePackHTTPPins(policy, selection); err != nil {
		return err
	}
	return control.runJob(ctx, a.cfg, selection, policy, io.Discard)
}
