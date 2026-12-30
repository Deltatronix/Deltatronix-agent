package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func zipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	_, err := gz.Write(data)
	if err != nil || gz.Close() != nil {
		t.Fatal("cannot compress the fixture")
	}
	return out.Bytes()
}

// leasedPartPayload is the assignment of shape-lease-jobs.ts in the Backend.
func leasedPartPayload(t *testing.T, lease, kind string, document, asset []byte) map[string]any {
	t.Helper()
	if document == nil {
		document = []byte(`{"features":[]}`)
	}
	operation := map[string]any{"kind": "regenerate"}
	if kind != "regenerate" {
		operation = map[string]any{"kind": "export", "format": kind, "qualityScale": 1}
	}
	assets := []any{}
	if asset != nil {
		assets = append(assets, map[string]any{"hash": hashNative(asset), "size": len(asset), "input": 1,
			"stored": map[string]any{"size": len(asset), "encoding": "identity"}})
	}
	return map[string]any{
		"contractVersion": 1, "requestId": leaseN(90), "documentId": "part", "version": 3, "snapshotId": "snapshot",
		"document": map[string]any{"hash": hashNative(document), "size": len(document), "input": 0,
			"stored": map[string]any{"size": len(zipped(t, document)), "encoding": "gzip"}},
		"assets": assets, "configurationId": nil, "operation": operation, "limits": nativePolicy,
		// The clock of the server is of no use to a device.
		"lease": map[string]any{"id": lease, "expiresAt": 1},
		"runtime": map[string]any{"artifactId": "shape-native-v1-fixture",
			"manifestUrl": "/compute/leases/" + lease + "/runtime/manifest", "archiveUrl": "/compute/leases/" + lease + "/runtime/archive"},
	}
}

func decodePart(t *testing.T, payload map[string]any) *nativePayload {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var p nativePayload
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestLeasedPartAcceptsOnlyItsOwnContract(t *testing.T) {
	f := leasedAssignment{LeaseID: leaseN(20)}
	fresh := func() map[string]any { return leasedPartPayload(t, leaseN(20), "step", nil, []byte("mesh")) }
	if err := validateLeasedPart(decodePart(t, fresh()), f); err != nil {
		t.Fatalf("the Backend's own assignment was refused: %v", err)
	}
	document := func(p map[string]any) map[string]any { return p["document"].(map[string]any) }
	asset := func(p map[string]any) map[string]any { return p["assets"].([]any)[0].(map[string]any) }
	for name, change := range map[string]func(p map[string]any){
		"other lease":      func(p map[string]any) { p["lease"].(map[string]any)["id"] = leaseN(21) },
		"older runtime":    func(p map[string]any) { p["runtime"].(map[string]any)["manifestUrl"] = "/compute/shape-runtime/x/manifest" },
		"foreign runtime":  func(p map[string]any) { p["runtime"].(map[string]any)["archiveUrl"] = "https://private.invalid/a" },
		"storage address":  func(p map[string]any) { document(p)["url"] = "https://private.invalid/a" },
		"no position":      func(p map[string]any) { delete(document(p), "input") },
		"wrong position":   func(p map[string]any) { asset(p)["input"] = 2 },
		"plain document":   func(p map[string]any) { document(p)["stored"].(map[string]any)["encoding"] = "identity" },
		"large stored":     func(p map[string]any) { document(p)["stored"].(map[string]any)["size"] = 5 << 20 },
		"large document":   func(p map[string]any) { document(p)["size"] = 5 << 20 },
		"other asset size": func(p map[string]any) { asset(p)["stored"].(map[string]any)["size"] = 5 },
		"other operation":  func(p map[string]any) { p["operation"] = map[string]any{"kind": "assembly-occupancy"} },
		"other format":     func(p map[string]any) { p["operation"] = map[string]any{"kind": "export", "format": "json"} },
		"other limits":     func(p map[string]any) { p["limits"] = map[string]any{"memoryBytes": 1} },
	} {
		p := fresh()
		change(p)
		if validateLeasedPart(decodePart(t, p), f) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestLeasedDocumentExpandsWithinItsSize(t *testing.T) {
	document := []byte(`{"features":[]}`)
	stored := zipped(t, document)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compute/leases/"+leaseN(20)+"/inputs/0" || r.Header.Get("X-DTX-Device-Session") != leaseN(1) {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		serveInput(w, "application/gzip", stored)
	}))
	defer server.Close()
	d, j := heldJob(t, server.URL)
	file := decodePart(t, leasedPartPayload(t, j.lease, "step", document, nil)).Document
	dest := filepath.Join(t.TempDir(), "document.json")
	if err := d.stageInput(context.Background(), j, file, dest); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, document) {
		t.Fatalf("staged %q, %v", got, err)
	}
	// The same declared size over a document that expands to far more.
	stored = zipped(t, bytes.Repeat([]byte(" "), 1<<20))
	file.Stored.Size = int64(len(stored))
	if err := d.stageInput(context.Background(), j, file, filepath.Join(t.TempDir(), "large.json")); err == nil {
		t.Fatal("a document over its declared size was staged")
	}
	if got, err := expand(stored, 100); err != nil || len(got) != 101 {
		t.Fatalf("expanded %d bytes past the limit, %v", len(got), err)
	}
}

func TestPartOutOfTimeNamesTheRunLimit(t *testing.T) {
	d, j := heldJob(t, "")
	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	p := decodePart(t, leasedPartPayload(t, j.lease, "regenerate", nil, nil))
	if _, err := (&agent{desk: d}).leasedPart(p)(ctx, j); err != errRunLimit {
		t.Fatalf("got %v", err)
	}
}

type exportFixture struct {
	dir              string
	p                *nativePayload
	file             map[string]any
	summary, receipt map[string]any
}

func newExport(t *testing.T, lease string, data []byte) exportFixture {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string][]byte{"export.bin": data, "result.json": []byte(`{}`)} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file := map[string]any{"hash": hashNative(data), "size": float64(len(data)), "format": "step"}
	return exportFixture{dir: dir, p: decodePart(t, leasedPartPayload(t, lease, "step", nil, nil)), file: file,
		summary: map[string]any{"bodyCount": 1, "file": file}, receipt: map[string]any{"cleanupVerified": true}}
}

func TestExportResumesAndCompletesOnce(t *testing.T) {
	old := retryPause
	retryPause = time.Millisecond
	t.Cleanup(func() { retryPause = old })
	data := []byte("ISO-10303-21")
	var stored []byte
	var bodies []string
	declared, lost := 0, false
	base := "/compute/leases/" + leaseN(20) + "/output"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer leased-token" || r.Header.Get("X-DTX-Device-Session") != leaseN(1) {
			t.Error("an export request without its device")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base:
			declared++
			var d struct {
				Hash, Format string
				Size         int
			}
			if json.Unmarshal(body, &d) != nil || d.Hash != hashNative(data) || d.Size != len(data) || d.Format != "step" {
				t.Errorf("wrong declaration: %s", body)
			}
			json.NewEncoder(w).Encode(map[string]any{"outputId": "output-1", "chunkBytes": 5, "received": len(stored)})
		case r.Method == http.MethodPut && r.URL.Path == base+"/"+strconv.Itoa(len(stored)):
			if r.Header.Get("Content-Type") != "application/octet-stream" || r.ContentLength != int64(len(body)) {
				t.Error("a chunk without its exact length or type")
			}
			stored = append(stored, body...)
			if !lost {
				lost = true
				panic(http.ErrAbortHandler) // the chunk arrived and its reply is lost
			}
			json.NewEncoder(w).Encode(map[string]any{"received": len(stored)})
		case r.Method == http.MethodPost && r.URL.Path == base+"/complete":
			bodies = append(bodies, string(body))
			switch len(bodies) {
			case 1:
				io.WriteString(w, `{"status":"retry","retryIn":100}`)
			case 2:
				panic(http.ErrAbortHandler)
			default:
				io.WriteString(w, `{"status":"stored"}`)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	d, j := heldJob(t, server.URL)
	x := newExport(t, j.lease, data)
	output, err := d.export(j.ctx, j, x.p, x.dir, x.file, x.summary, x.receipt)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, data) || declared != 2 || output["fileId"] != "output-1" {
		t.Fatalf("stored %q after %d declarations: %v", stored, declared, output)
	}
	if len(bodies) != 3 || bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatalf("the completion changed between tries: %v", bodies)
	}
	// The Backend compares the job.result that follows with this body, byte order included.
	final, err := partResult(x.p, x.summary, x.receipt, output)
	if err != nil || bodies[0] != `{"result":`+string(final)+`}` {
		t.Fatalf("the reported result differs from the completed one: %s and %s", final, bodies[0])
	}
}

func TestRefusedExportIsNotRepeated(t *testing.T) {
	for _, refused := range []string{"chunk", "complete"} {
		t.Run(refused, func(t *testing.T) {
			hits := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits[r.Method]++
				io.Copy(io.Discard, r.Body)
				switch {
				case strings.HasSuffix(r.URL.Path, "/output"):
					io.WriteString(w, `{"outputId":"output-1","chunkBytes":4194304,"received":0}`)
				case r.Method == http.MethodPut && refused == "chunk":
					http.Error(w, "private-fixture", http.StatusConflict)
				case r.Method == http.MethodPut:
					io.WriteString(w, `{"received":4}`)
				default:
					io.WriteString(w, `{"status":"refused","reason":"ACCESS_CHANGED"}`)
				}
			}))
			defer server.Close()
			d, j := heldJob(t, server.URL)
			x := newExport(t, j.lease, []byte("step"))
			if _, err := d.export(j.ctx, j, x.p, x.dir, x.file, x.summary, x.receipt); err != errExport {
				t.Fatalf("got %v", err)
			}
			posts := map[string]int{"chunk": 1, "complete": 2}[refused]
			if hits[http.MethodPut] != 1 || hits[http.MethodPost] != posts {
				t.Fatalf("a final refusal was repeated: %v", hits)
			}
		})
	}
}
