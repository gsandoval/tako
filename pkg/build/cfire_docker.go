package build

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var libTakoDockerMu sync.Mutex

// DefaultCfireBuilderImage is the local Linux/amd64 Debian 13 (trixie)
// container image used to cross-compile cfire + libtako service binaries
// from non-Linux/non-amd64 hosts (such as Apple Silicon macOS).
const DefaultCfireBuilderImage = "tako-cfire-builder:trixie-amd64"

func builderImage() string {
	if env := strings.TrimSpace(os.Getenv("TAKO_CFIRE_BUILDER_IMAGE")); env != "" {
		return env
	}
	return DefaultCfireBuilderImage
}

func hasNativeCrossToolchain() bool {
	if _, err := exec.LookPath("x86_64-linux-gnu-gcc"); err != nil {
		return false
	}
	if _, err := exec.LookPath("x86_64-linux-gnu-clang++"); err == nil {
		return true
	}
	if _, err := exec.LookPath("x86_64-linux-gnu-g++"); err == nil {
		return true
	}
	return false
}

func hasDockerBuilder(image string) bool {
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}
	return exec.Command("docker", "image", "inspect", image).Run() == nil
}

func ensureLibTakoDocker(dir, image string) (string, error) {
	libTakoDockerMu.Lock()
	defer libTakoDockerMu.Unlock()

	libDir := filepath.Join(dir, ".tako", "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return "", fmt.Errorf("creating .tako/lib directory: %w", err)
	}
	archivePath := filepath.Join(libDir, "libtako-linux-amd64.a")
	if _, err := os.Stat(archivePath); err == nil {
		return archivePath, nil
	}

	sdkDir := GetCfireIncludeDir()
	if sdkDir == "" {
		return "", fmt.Errorf("cannot locate tako/sdk/cfire/include (set TAKO_SDK_DIR)")
	}
	takoRoot := filepath.Dir(filepath.Dir(filepath.Dir(sdkDir)))
	if _, err := os.Stat(filepath.Join(takoRoot, "go.mod")); err != nil {
		return "", fmt.Errorf("cannot locate tako repository root from %s: %w", sdkDir, err)
	}

	var gomodcache string
	if out, err := exec.Command("go", "env", "GOMODCACHE").Output(); err == nil {
		gomodcache = strings.TrimSpace(string(out))
	}

	args := []string{
		"run", "--rm", "--platform", "linux/amd64",
		"-v", takoRoot + ":/tako:ro",
		"-v", dir + ":/work",
	}
	if gomodcache != "" {
		args = append(args, "-v", gomodcache+":/go/pkg/mod")
	}
	args = append(args,
		"-v", "tako-linux-amd64-gocache:/root/.cache/go-build",
		"-w", "/tako",
		"-e", "CGO_ENABLED=1",
		"-e", "GOOS=linux",
		"-e", "GOARCH=amd64",
		"-e", "CC=clang",
		image,
		"go", "build", "-trimpath", "-buildmode=c-archive",
		"-o", "/work/.tako/lib/libtako-linux-amd64.a", "./cmd/libtako",
	)
	cmd := exec.Command("docker", args...)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building linux-amd64 libtako in %s: %w: %s", image, err, strings.TrimSpace(string(msg)))
	}
	return archivePath, nil
}

func compileCfireViaDocker(dir, service, out, image string) (string, int64, error) {
	if _, err := ensureLibTakoDocker(dir, image); err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", 0, fmt.Errorf("creating .tako/bin directory: %w", err)
	}
	sdkDir := GetCfireIncludeDir()
	if sdkDir == "" {
		return "", 0, fmt.Errorf("cannot locate tako/sdk/cfire/include (set TAKO_SDK_DIR)")
	}

	args := []string{
		"run", "--rm", "--platform", "linux/amd64",
		"-v", sdkDir + ":/tako-sdk:ro",
		"-v", dir + ":/work",
		"-v", "tako-linux-amd64-cfirecache:/root/.cache/cfire",
		"-e", "HOME=/root",
		"-e", "XDG_CACHE_HOME=/root/.cache",
		"-w", "/work",
		image,
		"cfire", "build", "/work/.tako/gen/" + service + "/main.cf",
		"-o", "/work/.tako/bin/" + service + "-linux-amd64",
		"--link-lib", "/work/.tako/lib/libtako-linux-amd64.a",
		"--include", "/tako-sdk",
	}
	cmd := exec.Command("docker", args...)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return "", 0, fmt.Errorf("cfire build %s in %s: %w: %s", service, image, err, strings.TrimSpace(string(msg)))
	}
	info, err := os.Stat(out)
	if err != nil {
		return "", 0, err
	}
	return out, info.Size(), nil
}
