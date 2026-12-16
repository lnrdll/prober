package cmd

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVersionCmdDefaultMetadata(t *testing.T) {
	t.Parallel()

	buf := new(bytes.Buffer)
	root := NewRootCmd()
	root.SetArgs([]string{"version"})
	root.SetOut(buf)
	root.SetErr(buf)

	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("NewRootCmd().ExecuteContext(version) returned unexpected error: %v", err)
	}
	if got, want := buf.String(), "prober dev\n"; got != want {
		t.Errorf("prober version output = %q, want %q", got, want)
	}
}

func TestVersionCmdBuildInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info buildInfo
		want string
	}{
		{
			name: "default_metadata",
			info: buildInfo{version: "dev", commit: "none", date: "unknown"},
			want: "prober dev\n",
		},
		{
			name: "full_metadata",
			info: buildInfo{version: "v1.2.3", commit: "abc1234", date: "2026-05-19 10:11:12 UTC"},
			want: "prober v1.2.3 (abc1234 2026-05-19 10:11:12 UTC)\n",
		},
		{
			name: "empty_metadata",
			info: buildInfo{},
			want: "prober dev\n",
		},
		{
			name: "empty_version_with_commit_and_date",
			info: buildInfo{version: "", commit: "abc1234", date: "2026-05-19 10:11:12 UTC"},
			want: "prober dev (abc1234 2026-05-19 10:11:12 UTC)\n",
		},
		{
			name: "unknown_commit",
			info: buildInfo{version: "v1.2.3", commit: "unknown", date: "2026-05-19 10:11:12 UTC"},
			want: "prober v1.2.3\n",
		},
		{
			name: "none_commit",
			info: buildInfo{version: "v1.2.3", commit: "none", date: "2026-05-19 10:11:12 UTC"},
			want: "prober v1.2.3\n",
		},
		{
			name: "empty_commit",
			info: buildInfo{version: "v1.2.3", commit: "", date: "2026-05-19 10:11:12 UTC"},
			want: "prober v1.2.3\n",
		},
		{
			name: "unknown_date",
			info: buildInfo{version: "v1.2.3", commit: "abc1234", date: "unknown"},
			want: "prober v1.2.3\n",
		},
		{
			name: "none_date",
			info: buildInfo{version: "v1.2.3", commit: "abc1234", date: "none"},
			want: "prober v1.2.3\n",
		},
		{
			name: "empty_date",
			info: buildInfo{version: "v1.2.3", commit: "abc1234", date: ""},
			want: "prober v1.2.3\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			buf := new(bytes.Buffer)
			root := newRootCmd(tc.info)
			root.SetArgs([]string{"version"})
			root.SetOut(buf)
			root.SetErr(buf)

			if err := root.ExecuteContext(t.Context()); err != nil {
				t.Fatalf("newRootCmd(%+v).ExecuteContext(version) returned unexpected error: %v", tc.info, err)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("newRootCmd(%+v) version output = %q, want %q", tc.info, got, tc.want)
			}
		})
	}
}

func TestBuildArtifactScript(t *testing.T) {
	t.Parallel()

	repoCopy := copyBuildSourceOutsideGit(t)
	goBin := findGoBinDir(t)

	tests := []struct {
		name           string
		extraEnv       []string
		wantBuildLine  string
		wantVersionOut string
	}{
		{
			name:           "outside_git_defaults",
			wantBuildLine:  "Building dev (none) for ",
			wantVersionOut: "prober dev\n",
		},
		{
			name:           "version_set_outside_git",
			extraEnv:       []string{"VERSION=v1.2.3"},
			wantBuildLine:  "Building v1.2.3 (none) for ",
			wantVersionOut: "prober v1.2.3\n",
		},
		{
			name: "injects_version_commit_and_date",
			extraEnv: []string{
				"VERSION=v1.2.3",
				"COMMIT=abcdef1234567",
				"DATE=2026-05-19 10:11:12 UTC",
			},
			wantBuildLine:  "Building v1.2.3 (abcdef1) for ",
			wantVersionOut: "prober v1.2.3 (abcdef1 2026-05-19 10:11:12 UTC)\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			distDir := t.TempDir()
			scriptPath := filepath.Join(repoCopy, "scripts", "build-artifact.sh")
			buildCmd := exec.CommandContext(t.Context(), "bash", scriptPath)
			buildCmd.Env = buildArtifactEnv(repoCopy, distDir, goBin, tc.extraEnv...)

			buildOut, err := buildCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build-artifact.sh (%v) failed: %v\noutput:\n%s", tc.extraEnv, err, buildOut)
			}
			if got := string(buildOut); !strings.Contains(got, tc.wantBuildLine) {
				t.Errorf("build-artifact.sh (%v) output = %q, want substring %q", tc.extraEnv, got, tc.wantBuildLine)
			}

			binPath := extractBuiltBinary(t, distDir)
			versionOut, err := exec.CommandContext(t.Context(), binPath, "version").CombinedOutput()
			if err != nil {
				t.Fatalf("%s version failed: %v\noutput:\n%s", binPath, err, versionOut)
			}
			if got := string(versionOut); got != tc.wantVersionOut {
				t.Errorf("built prober version (%v) = %q, want %q", tc.extraEnv, got, tc.wantVersionOut)
			}
		})
	}
}

func copyBuildSourceOutsideGit(t *testing.T) string {
	t.Helper()

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("Setup: resolve repo root: %v", err)
	}

	dstRoot := filepath.Join(t.TempDir(), "prober-src")
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		t.Fatalf("Setup: create temp source dir %q: %v", dstRoot, err)
	}

	for _, name := range []string{"go.mod", "go.sum", "main.go"} {
		data, err := os.ReadFile(filepath.Join(repoRoot, name))
		if err != nil {
			t.Fatalf("Setup: read %q: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dstRoot, name), data, 0o644); err != nil {
			t.Fatalf("Setup: write %q: %v", name, err)
		}
	}

	for _, dir := range []string{"cmd", "internal"} {
		if err := os.CopyFS(filepath.Join(dstRoot, dir), os.DirFS(filepath.Join(repoRoot, dir))); err != nil {
			t.Fatalf("Setup: copy dir %q: %v", dir, err)
		}
	}

	scriptSrc := filepath.Join(repoRoot, "scripts", "build-artifact.sh")
	scriptData, err := os.ReadFile(scriptSrc)
	if err != nil {
		t.Fatalf("Setup: read %q: %v", scriptSrc, err)
	}
	if err := os.MkdirAll(filepath.Join(dstRoot, "scripts"), 0o755); err != nil {
		t.Fatalf("Setup: create scripts dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstRoot, "scripts", "build-artifact.sh"), scriptData, 0o755); err != nil {
		t.Fatalf("Setup: write build-artifact.sh: %v", err)
	}

	return dstRoot
}

func findGoBinDir(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("Setup: run go env GOROOT: %v", err)
	}
	goroot := strings.TrimSpace(string(out))
	if goroot == "" {
		t.Fatal("Setup: go env GOROOT returned empty string")
	}
	return filepath.Join(goroot, "bin")
}

func buildArtifactEnv(repoCopy, distDir, goBin string, extra ...string) []string {
	stripped := map[string]struct{}{
		"BIN_BASENAME":            {},
		"COMMIT":                  {},
		"DATE":                    {},
		"DIST_DIR":                {},
		"GIT_CEILING_DIRECTORIES": {},
		"GIT_DIR":                 {},
		"GIT_WORK_TREE":           {},
		"GITHUB_REF_NAME":         {},
		"GITHUB_SHA":              {},
		"GOARCH":                  {},
		"GOOS":                    {},
		"LDFLAGS":                 {},
		"PKG":                     {},
		"VERSION":                 {},
	}

	env := make([]string, 0, len(os.Environ())+len(extra)+5)
	hasPath := false
	for _, entry := range os.Environ() {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, skip := stripped[key]; skip {
			continue
		}
		if key == "PATH" {
			hasPath = true
			env = append(env, "PATH="+goBin+string(os.PathListSeparator)+val)
			continue
		}
		env = append(env, entry)
	}
	if !hasPath {
		env = append(env, "PATH="+goBin)
	}

	env = append(env,
		"GOOS="+runtime.GOOS,
		"GOARCH="+runtime.GOARCH,
		"DIST_DIR="+distDir,
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(repoCopy),
	)
	env = append(env, extra...)
	return env
}

func extractBuiltBinary(t *testing.T, distDir string) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		pattern := filepath.Join(distDir, "prober_*.zip")
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("Setup: glob %q: %v", pattern, err)
		}
		if len(matches) != 1 {
			t.Fatalf("Setup: glob %q matched %d files (%v), want 1", pattern, len(matches), matches)
		}
		return extractFromZip(t, matches[0], "prober.exe")
	}

	pattern := filepath.Join(distDir, "prober_*.tar.gz")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("Setup: glob %q: %v", pattern, err)
	}
	if len(matches) != 1 {
		t.Fatalf("Setup: glob %q matched %d files (%v), want 1", pattern, len(matches), matches)
	}
	return extractFromTarGz(t, matches[0], "prober")
}

func extractFromTarGz(t *testing.T, archivePath, targetName string) string {
	t.Helper()

	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatalf("Setup: open archive %q: %v", archivePath, err)
	}
	defer func() { _ = f.Close() }() // read-only archive

	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("Setup: open gzip stream %q: %v", archivePath, err)
	}
	defer func() { _ = gz.Close() }() // read-only gzip stream

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Setup: read tar entry from %q: %v", archivePath, err)
		}
		if filepath.Base(hdr.Name) != targetName {
			continue
		}
		dst := filepath.Join(t.TempDir(), targetName)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			t.Fatalf("Setup: create binary %q: %v", dst, err)
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			t.Fatalf("Setup: extract %q: %v", targetName, copyErr)
		}
		if closeErr != nil {
			t.Fatalf("Setup: close %q: %v", dst, closeErr)
		}
		return dst
	}

	t.Fatalf("Setup: binary %q not found in %q", targetName, archivePath)
	return ""
}

func extractFromZip(t *testing.T, archivePath, targetName string) string {
	t.Helper()

	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		t.Fatalf("Setup: open zip %q: %v", archivePath, err)
	}
	defer func() { _ = zr.Close() }() // read-only archive

	for _, file := range zr.File {
		if filepath.Base(file.Name) != targetName {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("Setup: open zip entry %q: %v", file.Name, err)
		}
		dst := filepath.Join(t.TempDir(), targetName)
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			_ = rc.Close() // cleanup on setup failure
			t.Fatalf("Setup: create binary %q: %v", dst, err)
		}
		_, copyErr := io.Copy(out, rc)
		closeOutErr := out.Close()
		closeInErr := rc.Close()
		if copyErr != nil {
			t.Fatalf("Setup: extract %q: %v", targetName, copyErr)
		}
		if closeOutErr != nil {
			t.Fatalf("Setup: close %q: %v", dst, closeOutErr)
		}
		if closeInErr != nil {
			t.Fatalf("Setup: close zip entry %q: %v", file.Name, closeInErr)
		}
		return dst
	}

	t.Fatalf("Setup: binary %q not found in %q", targetName, archivePath)
	return ""
}
