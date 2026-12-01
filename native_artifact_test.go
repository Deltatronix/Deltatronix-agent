package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func nativeArchiveFixture(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	truncated := false
	for _, h := range headers {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		// Oversized entries need only their header: extraction must reject
		// the declared size before attempting to copy their contents.
		if h.Size > 256<<20 {
			truncated = true
			break
		}
		if _, err := tw.Write(bytes.Repeat([]byte{0x61}, int(h.Size))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil && !truncated {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestNativeArchiveOptionalSolverWasm(t *testing.T) {
	for _, solver := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "solver"}[solver], func(t *testing.T) {
			headers := []tar.Header{
				{Name: "shape-native", Typeflag: tar.TypeReg, Size: 1},
				{Name: "replicad_single.wasm", Typeflag: tar.TypeReg, Size: 2},
			}
			if solver {
				headers = append(headers, tar.Header{Name: "planegcs.wasm", Typeflag: tar.TypeReg, Size: 3, Mode: 0777})
			}
			dest := t.TempDir()
			if err := unpackNativeArchive(nativeArchiveFixture(t, headers...), dest); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dest, "planegcs.wasm"))
			if !solver {
				if !os.IsNotExist(err) {
					t.Fatalf("legacy archive unexpectedly has solver: %v", err)
				}
				return
			}
			if err != nil || string(data) != "aaa" {
				t.Fatalf("solver bytes changed: %q, %v", data, err)
			}
			info, err := os.Stat(filepath.Join(dest, "planegcs.wasm"))
			if err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("solver permissions: %v, %v", info, err)
			}
		})
	}
}

func TestNativeArchiveSolverRetainsExtractionGuards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []tar.Header
		want    string
	}{
		{"arbitrary", []tar.Header{{Name: "arbitrary.wasm", Typeflag: tar.TypeReg}}, "unexpected native archive entry"},
		{"nested solver", []tar.Header{{Name: "runtime/planegcs.wasm", Typeflag: tar.TypeReg}}, "unexpected native archive entry"},
		{"duplicate", []tar.Header{{Name: "planegcs.wasm", Typeflag: tar.TypeReg}, {Name: "./planegcs.wasm", Typeflag: tar.TypeReg}}, "file exists"},
		{"symlink", []tar.Header{{Name: "planegcs.wasm", Typeflag: tar.TypeSymlink, Linkname: "replicad_single.wasm"}}, "nonregular entry"},
		{"hardlink", []tar.Header{{Name: "planegcs.wasm", Typeflag: tar.TypeLink, Linkname: "replicad_single.wasm"}}, "nonregular entry"},
		{"traversal", []tar.Header{{Name: "../planegcs.wasm", Typeflag: tar.TypeReg}}, "unsafe native archive path"},
		{"absolute", []tar.Header{{Name: "/planegcs.wasm", Typeflag: tar.TypeReg}}, "unsafe native archive path"},
		{"backslash", []tar.Header{{Name: `runtime\planegcs.wasm`, Typeflag: tar.TypeReg}}, "unsafe native archive path"},
		{"size limit", []tar.Header{{Name: "planegcs.wasm", Typeflag: tar.TypeReg, Size: (256 << 20) + 1}}, "native archive exceeds limit"},
		{"required files", []tar.Header{{Name: "planegcs.wasm", Typeflag: tar.TypeReg}}, "native archive missing shape-native"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := unpackNativeArchive(nativeArchiveFixture(t, tc.headers...), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
