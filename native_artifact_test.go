package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func assertNativeArchiveDataFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("%s is not regular: %v", path, info.Mode())
	}
	if runtime.GOOS != "windows" {
		if info.Mode().Perm() != 0644 {
			t.Fatalf("%s permissions: %v", path, info.Mode())
		}
		return
	}
	// Windows reports the read-only attribute through Go's permission bits;
	// POSIX execute bits and 0644 do not describe Windows ACLs.
	if info.Mode().Perm()&0200 == 0 {
		t.Fatalf("%s is read-only: %v", path, info.Mode())
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("%s is not writable: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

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
			assertNativeArchiveDataFile(t, filepath.Join(dest, "planegcs.wasm"))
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

func TestNativeArchiveOptionalTextFontPair(t *testing.T) {
	for _, font := range []bool{false, true} {
		for _, solver := range []bool{false, true} {
			name := fmt.Sprintf("font=%t/solver=%t", font, solver)
			t.Run(name, func(t *testing.T) {
				headers := []tar.Header{
					{Name: "shape-native", Typeflag: tar.TypeReg, Size: 1},
					{Name: "replicad_single.wasm", Typeflag: tar.TypeReg, Size: 2},
					{Name: "LICENSES/legacy-license.txt", Typeflag: tar.TypeReg, Size: 3},
				}
				if solver {
					headers = append(headers, tar.Header{Name: "planegcs.wasm", Typeflag: tar.TypeReg, Size: 4})
				}
				if font {
					headers = append(headers,
						tar.Header{Name: nativeTextFont, Typeflag: tar.TypeReg, Size: 5, Mode: 0777},
						tar.Header{Name: nativeTextFontLicense, Typeflag: tar.TypeReg, Size: 6, Mode: 0777},
					)
				}
				if font && solver {
					// Member order must not affect pairing.
					last := len(headers) - 1
					headers[last-1], headers[last] = headers[last], headers[last-1]
				}
				dest := t.TempDir()
				if err := unpackNativeArchive(nativeArchiveFixture(t, headers...), dest); err != nil {
					t.Fatal(err)
				}
				for index, member := range []string{nativeTextFont, nativeTextFontLicense} {
					path := filepath.Join(dest, member)
					data, err := os.ReadFile(path)
					if !font {
						if !os.IsNotExist(err) {
							t.Fatalf("fontless archive acquired %s: %v", member, err)
						}
						continue
					}
					if err != nil || string(data) != strings.Repeat("a", 5+index) {
						t.Fatalf("%s bytes changed: %q, %v", member, data, err)
					}
					assertNativeArchiveDataFile(t, path)
				}
			})
		}
	}
}

func TestNativeArchiveCanonicalLicensePaths(t *testing.T) {
	for _, prefix := range []string{"", "./"} {
		t.Run(fmt.Sprintf("prefix=%q", prefix), func(t *testing.T) {
			headers := []tar.Header{}
			for _, name := range []string{"shape-native", "replicad_single.wasm", nativeTextFont, nativeTextFontLicense, "LICENSES/nested/legacy.txt"} {
				headers = append(headers, tar.Header{Name: prefix + name, Typeflag: tar.TypeReg, Size: 3})
			}
			dest := t.TempDir()
			if err := unpackNativeArchive(nativeArchiveFixture(t, headers...), dest); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{nativeTextFontLicense, "LICENSES/nested/legacy.txt"} {
				local := filepath.Join(dest, filepath.FromSlash(name))
				data, err := os.ReadFile(local)
				if err != nil || string(data) != "aaa" {
					t.Fatalf("%s bytes changed: %q, %v", name, data, err)
				}
				assertNativeArchiveDataFile(t, local)
			}
		})
	}
}

func TestNativeArchiveRejectsNoncanonicalDirectories(t *testing.T) {
	names := []string{"..", "../escape", "/escape", "LICENSES/..", "LICENSES//nested", "LICENSES/./nested", `LICENSES\nested`}
	if runtime.GOOS == "windows" {
		names = append(names, "C:escape", "C:/escape", "LICENSES/NUL", "LICENSES/legacy.txt:stream")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			err := unpackNativeArchive(nativeArchiveFixture(t, tar.Header{Name: name, Typeflag: tar.TypeDir}), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "unsafe native archive path") {
				t.Fatalf("got %v, want unsafe native archive path", err)
			}
		})
	}
}

func TestNativeArchiveTextFontRetainsExtractionGuards(t *testing.T) {
	font := tar.Header{Name: nativeTextFont, Typeflag: tar.TypeReg, Size: 1}
	license := tar.Header{Name: nativeTextFontLicense, Typeflag: tar.TypeReg, Size: 1}
	for _, tc := range []struct {
		name    string
		headers []tar.Header
		want    string
	}{
		{"missing license", []tar.Header{font}, "must pair"},
		{"missing font", []tar.Header{license}, "must pair"},
		{"near font name", []tar.Header{{Name: "Inter-regular.ttf", Typeflag: tar.TypeReg}, license}, "unexpected native archive entry"},
		{"variable font", []tar.Header{{Name: "InterVariable.ttf", Typeflag: tar.TypeReg}, license}, "unexpected native archive entry"},
		{"nested font", []tar.Header{{Name: "fonts/Inter-Regular.ttf", Typeflag: tar.TypeReg}, license}, "unexpected native archive entry"},
		{"near license name", []tar.Header{font, {Name: "LICENSES/inter-ofl.txt", Typeflag: tar.TypeReg}}, "must pair"},
		{"font traversal", []tar.Header{{Name: "../Inter-Regular.ttf", Typeflag: tar.TypeReg}, license}, "unsafe native archive path"},
		{"license traversal", []tar.Header{font, {Name: "LICENSES/../Inter-OFL.txt", Typeflag: tar.TypeReg}}, "unsafe native archive path"},
		{"absolute font", []tar.Header{{Name: "/Inter-Regular.ttf", Typeflag: tar.TypeReg}, license}, "unsafe native archive path"},
		{"backslash", []tar.Header{font, {Name: `LICENSES\Inter-OFL.txt`, Typeflag: tar.TypeReg}}, "unsafe native archive path"},
		{"font symlink", []tar.Header{{Name: nativeTextFont, Typeflag: tar.TypeSymlink, Linkname: "shape-native"}, license}, "nonregular entry"},
		{"license symlink", []tar.Header{font, {Name: nativeTextFontLicense, Typeflag: tar.TypeSymlink, Linkname: "shape-native"}}, "nonregular entry"},
		{"license hardlink", []tar.Header{font, {Name: nativeTextFontLicense, Typeflag: tar.TypeLink, Linkname: "shape-native"}}, "nonregular entry"},
		{"font directory", []tar.Header{{Name: nativeTextFont, Typeflag: tar.TypeDir}, license}, "nonregular entry"},
		{"license directory", []tar.Header{font, {Name: nativeTextFontLicense, Typeflag: tar.TypeDir}}, "nonregular entry"},
		{"font duplicate", []tar.Header{font, license, {Name: "./Inter-Regular.ttf", Typeflag: tar.TypeReg}}, "file exists"},
		{"license duplicate", []tar.Header{font, license, {Name: "./LICENSES/Inter-OFL.txt", Typeflag: tar.TypeReg}}, "file exists"},
		{"size limit", []tar.Header{{Name: nativeTextFont, Typeflag: tar.TypeReg, Size: (256 << 20) + 1}}, "native archive exceeds limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := []tar.Header{
				{Name: "shape-native", Typeflag: tar.TypeReg, Size: 1},
				{Name: "replicad_single.wasm", Typeflag: tar.TypeReg, Size: 2},
			}
			headers = append(headers, tc.headers...)
			err := unpackNativeArchive(nativeArchiveFixture(t, headers...), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
