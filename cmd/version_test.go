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

	"github.com/lnrdll/prober/internal/prober"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersionCmd(t *testing.T) {
	t.Parallel()

	t.Run("NewRootCmd prints default linker metadata", func(t *testing.T) {
		t.Parallel()

		buf := &bytes.Buffer{}
		root := NewRootCmd()
		root.SetArgs([]string{"version"})
		root.SetOut(buf)
		root.SetErr(buf)

		require.NoError(t, root.Execute())
		assert.Equal(t, "prober dev\n", buf.String())
	})

	tests := []struct {
		name     string
		info     buildInfo
		expected string
	}{
		{
			name:     "default metadata",
			info:     buildInfo{version: "dev", commit: "none", date: "unknown"},
			expected: "prober dev\n",
		},
		{
			name:     "full metadata",
			info:     buildInfo{version: "v1.2.3", commit: "abc1234", date: "2026-05-19 10:11:12 UTC"},
			expected: "prober v1.2.3 (abc1234 2026-05-19 10:11:12 UTC)\n",
		},
		{
			name:     "empty metadata defaults version to dev",
			info:     buildInfo{},
			expected: "prober dev\n",
		},
		{
			name:     "empty version with commit and date defaults version to dev",
			info:     buildInfo{version: "", commit: "abc1234", date: "2026-05-19 10:11:12 UTC"},
			expected: "prober dev (abc1234 2026-05-19 10:11:12 UTC)\n",
		},
		{
			name:     "partial metadata with unknown commit omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "unknown", date: "2026-05-19 10:11:12 UTC"},
			expected: "prober v1.2.3\n",
		},
		{
			name:     "partial metadata with none commit omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "none", date: "2026-05-19 10:11:12 UTC"},
			expected: "prober v1.2.3\n",
		},
		{
			name:     "partial metadata with empty commit omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "", date: "2026-05-19 10:11:12 UTC"},
			expected: "prober v1.2.3\n",
		},
		{
			name:     "partial metadata with unknown date omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "abc1234", date: "unknown"},
			expected: "prober v1.2.3\n",
		},
		{
			name:     "partial metadata with none date omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "abc1234", date: "none"},
			expected: "prober v1.2.3\n",
		},
		{
			name:     "partial metadata with empty date omits parenthetical",
			info:     buildInfo{version: "v1.2.3", commit: "abc1234", date: ""},
			expected: "prober v1.2.3\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			buf := &bytes.Buffer{}
			root := newRootCmd(prober.Runner{}, tt.info)
			root.SetArgs([]string{"version"})
			root.SetOut(buf)
			root.SetErr(buf)

			require.NoError(t, root.Execute())
			assert.Equal(t, tt.expected, buf.String())
		})
	}
}

func TestBuildArtifactScript(t *testing.T) {
	t.Parallel()

	repoCopy := copyBuildSourceOutsideGit(t)
	goBin := findGoBinDir(t)

	tests := []struct {
		name               string
		extraEnv           []string
		expectedBuildLine  string
		expectedVersionOut string
	}{
		{
			name:               "falls back to dev and none outside git",
			expectedBuildLine:  "Building dev (none) for ",
			expectedVersionOut: "prober dev\n",
		},
		{
			name:               "omits commit and date when version is set outside git",
			extraEnv:           []string{"VERSION=v1.2.3"},
			expectedBuildLine:  "Building v1.2.3 (none) for ",
			expectedVersionOut: "prober v1.2.3\n",
		},
		{
			name: "injects version commit and date into cmd package",
			extraEnv: []string{
				"VERSION=v1.2.3",
				"COMMIT=abcdef1234567",
				"DATE=2026-05-19 10:11:12 UTC",
			},
			expectedBuildLine:  "Building v1.2.3 (abcdef1) for ",
			expectedVersionOut: "prober v1.2.3 (abcdef1 2026-05-19 10:11:12 UTC)\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			distDir := t.TempDir()
			scriptPath := filepath.Join(repoCopy, "scripts", "build-artifact.sh")
			buildCmd := exec.Command("bash", scriptPath)
			buildCmd.Env = buildArtifactEnv(repoCopy, distDir, goBin, tt.extraEnv...)

			buildOut, err := buildCmd.CombinedOutput()
			require.NoError(t, err, "build-artifact.sh failed: %s", string(buildOut))
			assert.Contains(t, string(buildOut), tt.expectedBuildLine)

			binPath := extractBuiltBinary(t, distDir)
			versionOut, err := exec.Command(binPath, "version").CombinedOutput()
			require.NoError(t, err, "prober version failed: %s", string(versionOut))
			assert.Equal(t, tt.expectedVersionOut, string(versionOut))
		})
	}
}

func copyBuildSourceOutsideGit(t *testing.T) string {
	t.Helper()

	repoRoot, err := filepath.Abs("..")
	require.NoError(t, err)

	dstRoot := filepath.Join(t.TempDir(), "prober-src")
	require.NoError(t, os.MkdirAll(dstRoot, 0755))

	for _, name := range []string{"go.mod", "go.sum", "main.go"} {
		data, readErr := os.ReadFile(filepath.Join(repoRoot, name))
		require.NoError(t, readErr)
		require.NoError(t, os.WriteFile(filepath.Join(dstRoot, name), data, 0644))
	}

	for _, dir := range []string{"cmd", "internal"} {
		require.NoError(t, os.CopyFS(filepath.Join(dstRoot, dir), os.DirFS(filepath.Join(repoRoot, dir))))
	}

	scriptSrc := filepath.Join(repoRoot, "scripts", "build-artifact.sh")
	scriptData, err := os.ReadFile(scriptSrc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dstRoot, "scripts"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dstRoot, "scripts", "build-artifact.sh"), scriptData, 0755))

	return dstRoot
}

func findGoBinDir(t *testing.T) string {
	t.Helper()

	out, err := exec.Command("go", "env", "GOROOT").Output()
	require.NoError(t, err)
	goroot := strings.TrimSpace(string(out))
	require.NotEmpty(t, goroot)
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
		matches, err := filepath.Glob(filepath.Join(distDir, "prober_*.zip"))
		require.NoError(t, err)
		require.Len(t, matches, 1)
		return extractFromZip(t, matches[0], "prober.exe")
	}

	matches, err := filepath.Glob(filepath.Join(distDir, "prober_*.tar.gz"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	return extractFromTarGz(t, matches[0], "prober")
}

func extractFromTarGz(t *testing.T, archivePath, targetName string) string {
	t.Helper()

	f, err := os.Open(archivePath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		require.NoError(t, nextErr)
		if filepath.Base(hdr.Name) != targetName {
			continue
		}
		dst := filepath.Join(t.TempDir(), targetName)
		out, createErr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		require.NoError(t, createErr)
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		require.NoError(t, copyErr)
		require.NoError(t, closeErr)
		return dst
	}

	t.Fatalf("binary %q not found in %s", targetName, archivePath)
	return ""
}

func extractFromZip(t *testing.T, archivePath, targetName string) string {
	t.Helper()

	zr, err := zip.OpenReader(archivePath)
	require.NoError(t, err)
	defer func() { _ = zr.Close() }()

	for _, file := range zr.File {
		if filepath.Base(file.Name) != targetName {
			continue
		}
		rc, openErr := file.Open()
		require.NoError(t, openErr)
		dst := filepath.Join(t.TempDir(), targetName)
		out, createErr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		require.NoError(t, createErr)
		_, copyErr := io.Copy(out, rc)
		closeOutErr := out.Close()
		closeInErr := rc.Close()
		require.NoError(t, copyErr)
		require.NoError(t, closeOutErr)
		require.NoError(t, closeInErr)
		return dst
	}

	t.Fatalf("binary %q not found in %s", targetName, archivePath)
	return ""
}
