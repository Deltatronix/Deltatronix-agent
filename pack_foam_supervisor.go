package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"time"

	"github.com/deltatronix/dtx-agent/internal/boundedoutput"
	"github.com/deltatronix/dtx-agent/internal/packruntime"
)

var foamZipName = regexp.MustCompile(`(?i)^[a-z0-9_-]{1,200}\.foam\.zip$`)

type foamControl struct {
	Type            string    `json:"type"`
	ContractVersion int       `json:"contractVersion"`
	Action          string    `json:"action"`
	Sequence        int       `json:"sequence"`
	Fence           foamFence `json:"fence"`
}

func runPackFoamContainer(ctx context.Context, runtimeDir, inputDir, outputDir string, job foamAssignment, authorize func(context.Context) error) (receipt foamReceipt, err error) {
	if err = validateNativeMountPaths(runtimeDir, inputDir, outputDir); err != nil {
		return
	}
	name := "dtx-foam-" + hashNative([]byte(job.Fence.AgentID))[:12] + "-" + job.Fence.LeaseID
	args := append(nativeContainerBaseArgs(name, runtimeDir, inputDir, outputDir, "foam"), "--entrypoint", "/runtime/pack-foam", nativeImage)
	// An interrupted create can still leave a labeled container for this exact lease.
	if err = exec.CommandContext(ctx, "docker", args...).Run(); err != nil {
		return receipt, errors.Join(err, removeNativeContainer(name))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "start", "--attach", "--interactive", name)
	cmd.Stderr = &boundedoutput.Buffer{Max: 16 << 10, Overflow: cancel}
	waited := false
	defer func() {
		if cleanupErr := removeNativeContainer(name); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		if !waited && cmd.Process != nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return receipt, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return receipt, err
	}
	if err := cmd.Start(); err != nil {
		return receipt, err
	}
	responses := bufio.NewScanner(io.LimitReader(stdout, 64<<10))
	lineLimit := 4096
	if job.ContractVersion == 2 {
		lineLimit = packFoamMetadataBytes
	}
	responses.Buffer(make([]byte, 4096), lineLimit)
	sequence := 0
	complete := false
	for responses.Scan() {
		var header struct {
			Type string `json:"type"`
		}
		if complete || json.Unmarshal(responses.Bytes(), &header) != nil {
			return receipt, errors.New("Invalid Pack foam capsule output order")
		}
		switch header.Type {
		case "revalidate":
			var control foamControl
			if decodePackHTTP(responses.Bytes(), &control) != nil || control.ContractVersion != job.ContractVersion || control.Action != packFoamAction ||
				control.Sequence != sequence+1 || control.Sequence > 8 || control.Fence != job.Fence {
				return receipt, errors.New("Pack foam capsule requested foreign or replayed authority")
			}
			if sequence == 0 {
				if _, err := readNativeCgroupControls(ctx, name, job.Fence.JobID); err != nil {
					return receipt, err
				}
			}
			if err := authorize(ctx); err != nil {
				return receipt, err
			}
			sequence++
			control.Type = "allow"
			if err := json.NewEncoder(stdin).Encode(control); err != nil {
				return receipt, err
			}
		case "result":
			var result struct {
				Type string `json:"type"`
				foamReceipt
			}
			if sequence == 0 || decodePackHTTP(responses.Bytes(), &result) != nil || result.validateInputs(job.SnapshotBytes) != nil ||
				!reflect.DeepEqual(result.foamIdentity, job.foamIdentity) ||
				!foamZipName.MatchString(result.Filename) || !packHTTPHash.MatchString(result.SHA256) || result.ByteSize < 22 || result.ByteSize > packFoamOutputBytes {
				return receipt, errors.New("Pack foam capsule result does not match the live job")
			}
			receipt, complete = result.foamReceipt, true
		default:
			return receipt, errors.New("Pack foam capsule refused the assigned revision")
		}
	}
	if err := responses.Err(); err != nil {
		return receipt, err
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		return receipt, err
	}
	if !complete || ctx.Err() != nil {
		return receipt, errors.New("Pack foam capsule did not complete while authorized")
	}
	_, err = inspectNativeReceipt(name)
	return receipt, err
}

func runClaimedPackFoam(ctx context.Context, client packFoamHTTP, profile packFoamProfile, claim *foamClaim, assertApproved func() error) error {
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(claim.DeadlineAt))
	defer cancel()
	lease := time.AfterFunc(time.Until(time.UnixMilli(claim.LeaseExpiresAt)), cancel)
	defer lease.Stop()
	stage, err := os.MkdirTemp("", "dtx-pack-foam-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	runtimeDir, inputDir, outputDir := filepath.Join(stage, "runtime"), filepath.Join(stage, "input"), filepath.Join(stage, "output")
	for _, path := range []string{runtimeDir, inputDir, outputDir} {
		if err := os.Mkdir(path, 0o755); err != nil {
			return err
		}
	}
	// The scratch parent is private to the Agent; only this output mount is writable to the guest.
	if err := os.Chmod(outputDir, 0o733); err != nil {
		return err
	}
	if err := stagePackFoamRuntime(profile, runtimeDir); err != nil {
		return err
	}
	if err := stagePackFoamInputs(ctx, client, claim, inputDir); err != nil {
		return err
	}
	authorize := func(active context.Context) error {
		if err := assertApproved(); err != nil {
			return err
		}
		if err := client.renew(active, claim); err != nil {
			return err
		}
		if !lease.Stop() || active.Err() != nil {
			return errors.New("Pack foam lease expired during renewal")
		}
		lease.Reset(time.Until(time.UnixMilli(claim.LeaseExpiresAt)))
		return nil
	}
	receipt, err := runPackFoamContainer(ctx, runtimeDir, inputDir, outputDir, claim.foamAssignment, authorize)
	if err != nil {
		return err
	}
	archive, err := packruntime.ReadRegularFile(filepath.Join(outputDir, "foam.zip"), packFoamOutputBytes)
	if err != nil || int64(len(archive)) != receipt.ByteSize || !bytes.HasPrefix(archive, []byte{'P', 'K', 3, 4}) || hashNative(archive) != receipt.SHA256 {
		return errors.New("Pack foam archive differs from the accepted capsule receipt")
	}
	if err := authorize(ctx); err != nil {
		return err
	}
	return client.submit(ctx, receipt, archive)
}

func stagePackFoamInputs(ctx context.Context, client packFoamHTTP, claim *foamClaim, inputDir string) error {
	assignment, err := json.Marshal(claim.foamAssignment)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inputDir, "assignment.json"), assignment, 0o444); err != nil {
		return err
	}
	snapshot, err := client.input(ctx, claim.Fence, "snapshot", claim.SnapshotBytes, claim.Revision.ContentHash)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inputDir, "snapshot.json"), snapshot, 0o444); err != nil {
		return err
	}
	if pin := claim.SourcePin.value; pin != nil {
		occupancy, err := client.input(ctx, claim.Fence, "occupancy", pin.Output.ByteSize, pin.Output.ContentHash)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(inputDir, "occupancy.json"), occupancy, 0o444); err != nil {
			return err
		}
	}
	for i, dep := range claim.Dependencies.value {
		index := strconv.Itoa(i)
		data, err := client.input(ctx, claim.Fence, "dependency/"+index, dep.ByteSize, dep.ContentHash)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(inputDir, "dependency-"+index), data, 0o444); err != nil {
			return err
		}
	}
	return nil
}

func (a *agent) packFoamLoop() {
	profile, err := loadPackFoamProfile(a.cfg)
	if err != nil {
		log.Printf("Pack foam approval is invalid")
		return
	}
	if profile == nil {
		return
	}
	if _, err := checkedPackFoamManifest(*profile); err != nil {
		log.Printf("Pack foam signed runtime is unavailable")
		return
	}
	if probeNativeContainer(a.ctx) != nil {
		log.Printf("Pack foam host controls are unavailable")
		return
	}
	client := packFoamHTTP{base: profile.APIURL, token: a.cfg.AgentToken, client: &http.Client{
		Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	defer client.client.CloseIdleConnections()
	assertApproved := func() error {
		current, err := loadPackFoamProfile(a.cfg)
		if err != nil || current == nil || *current != *profile {
			return errors.New("Pack foam local scope was removed")
		}
		_, err = checkedPackFoamManifest(*current)
		return err
	}
	interval := time.NewTicker(5 * time.Second)
	defer interval.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-interval.C:
			if assertApproved() != nil {
				return
			}
			a.claimPackFoamSlot(client, *profile, assertApproved)
		}
	}
}

func (a *agent) claimPackFoamSlot(client packFoamHTTP, profile packFoamProfile, assertApproved func() error) {
	err := a.withPackJobSlot("", func(ctx context.Context) error {
		if err := reconcileOwnedNativeContainers(ctx, a.cfg.AgentID, "foam"); err != nil {
			return errors.New("Pack foam cannot verify cleanup of earlier containers")
		}
		claimCtx, stopClaim := context.WithTimeout(ctx, 3*time.Second)
		claim, err := client.claim(claimCtx, profile)
		stopClaim()
		if err != nil || claim == nil {
			return err
		}
		return runClaimedPackFoam(ctx, client, profile, claim, assertApproved)
	})
	if err != nil && a.ctx.Err() == nil {
		log.Printf("Pack foam claim or execution refused")
	}
}
