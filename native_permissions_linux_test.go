package main

import (
	"archive/tar"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Change umask only in a dedicated subprocess: it is process-wide and other
// tests or application goroutines must never observe a temporary relaxation.
func TestNativeStagingRestrictiveUmask(t *testing.T) {
	if os.Getenv("DTX_TEST_NATIVE_UMASK") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNativeStagingRestrictiveUmask$", "-test.v")
		cmd.Env = append(os.Environ(), "DTX_TEST_NATIVE_UMASK=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restrictive umask subprocess: %v\n%s", err, out)
		}
		return
	}
	syscall.Umask(0077)
	root := t.TempDir()
	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Error(err)
			return
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s permissions = %04o; want %04o for container UID 65534", path, got, want)
		}
	}
	input := filepath.Join(root, "input")
	runtimeDir := filepath.Join(root, "runtime")
	for _, path := range []string{input, filepath.Join(input, "assets"), filepath.Join(input, "sources"), runtimeDir} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("synthetic native staging input")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	file := nativeFile{Hash: hashNative(data), Size: int64(len(data)), URL: server.URL}
	for _, path := range []string{"document.json", filepath.Join("assets", file.Hash)} {
		dest := filepath.Join(input, path)
		if err := fetchNativeInput(context.Background(), file, dest); err != nil {
			t.Fatal(err)
		}
		assertMode(dest, 0644)
	}
	p := &nativePayload{SourceDocuments: []nativeSourceDocument{{Document: file}}, Operation: []byte(`{"kind":"regenerate"}`)}
	if err := stageNativeSources(context.Background(), p, input); err != nil {
		t.Fatal(err)
	}
	assertMode(filepath.Join(input, "sources", file.Hash+".json"), 0644)
	if err := writeNativeJobManifest(input, p); err != nil {
		t.Fatal(err)
	}
	assertMode(filepath.Join(input, "job.json"), 0644)
	headers := []tar.Header{
		{Name: "shape-native", Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: "replicad_single.wasm", Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: "planegcs.wasm", Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: nativeTextFont, Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: nativeTextFontLicense, Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: "LICENSES/explicit/nested", Typeflag: tar.TypeDir, Mode: 0777},
		{Name: "LICENSES/implicit/nested/license.txt", Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
		{Name: "NOTICE", Typeflag: tar.TypeReg, Size: 1, Mode: 0777},
	}
	if err := unpackNativeArchive(nativeArchiveFixture(t, headers...), runtimeDir); err != nil {
		t.Fatal(err)
	}
	for _, h := range headers {
		want := os.FileMode(0644)
		if h.Name == "shape-native" || h.Typeflag == tar.TypeDir {
			want = 0755
		}
		assertMode(filepath.Join(runtimeDir, h.Name), want)
	}
	for _, name := range []string{"LICENSES", "LICENSES/explicit", "LICENSES/implicit", "LICENSES/implicit/nested"} {
		assertMode(filepath.Join(runtimeDir, name), 0755)
	}
	// The private parent is not bind-mounted and must retain service privacy.
	assertMode(root, 0700)
	assertMode(input, 0755)
	assertMode(runtimeDir, 0755)
}
