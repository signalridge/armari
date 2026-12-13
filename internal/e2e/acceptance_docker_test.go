//go:build acceptance && !windows

package e2e_test

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAcceptanceDockerHeadless is scenario 5: build the repository Dockerfile,
// initialise a library in a fresh named volume, run `armari serve` in the
// container, and check the container healthcheck, /healthz and /readyz, plus an
// authenticated MCP call with a PAT, through a published loopback port.
//
// It is skipped unless the Docker daemon answers and ARMARI_ACCEPTANCE_DOCKER=1
// is set, because the image build downloads base images and Go/npm modules
// (the only scenario besides the arXiv fetch that needs the network).
func TestAcceptanceDockerHeadless(t *testing.T) {
	if os.Getenv("ARMARI_ACCEPTANCE_DOCKER") != "1" {
		t.Skip("set ARMARI_ACCEPTANCE_DOCKER=1 to build and run the container smoke test (needs network for the image build)")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("docker daemon is not available: %v %s", err, out)
	}
	docker := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("docker", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	image := "armari-acceptance:" + suffix
	volume := "armari-acceptance-" + suffix
	container := "armari-acceptance-" + suffix

	root := testRepoRoot(t)
	acStep(t, "docker_build", func(t *testing.T) {
		cmd := exec.Command("docker", "build", "-t", image, root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("docker build: %v\n%s", err, out)
		}
	})
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", container).Run()
		_ = exec.Command("docker", "volume", "rm", "-f", volume).Run()
		_ = exec.Command("docker", "rmi", "-f", image).Run()
	})

	certPath, keyPath, pool := acGenTLS(t)
	cfgDir := t.TempDir()
	cfg := `config_version = 1
[remote]
enabled = true
listen = "0.0.0.0:8443"
public_url = "https://localhost:8443"
tls_cert = "/etc/armari/cert.pem"
tls_key = "/etc/armari/key.pem"
`
	cfgPath := filepath.Join(cfgDir, "config.toml")
	for p, b := range map[string]string{cfgPath: cfg} {
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The container runs as uid 65532: make the mounted files world-readable.
	for _, p := range []string{certPath, keyPath} {
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mounts := []string{
		"-v", volume + ":/var/lib/armari",
		"-v", cfgPath + ":/etc/armari/config.toml:ro",
		"-v", certPath + ":/etc/armari/cert.pem:ro",
		"-v", keyPath + ":/etc/armari/key.pem:ro",
		"-e", "ARMARI_CONFIG=/etc/armari/config.toml",
		"-e", "ARMARI_SECRET_STORE=memory",
	}

	acStep(t, "library_init_in_volume", func(t *testing.T) {
		docker("volume", "create", volume)
		args := append([]string{"run", "--rm"}, mounts...)
		args = append(args, image, "library", "init", "--json")
		out := docker(args...)
		if !strings.Contains(out, `"initialized":true`) {
			t.Fatalf("unexpected library init output: %s", out)
		}
	})

	port := ""
	acStep(t, "serve_healthcheck_and_remote_listener", func(t *testing.T) {
		args := append([]string{"run", "-d", "--name", container, "-p", "127.0.0.1::8443"}, mounts...)
		args = append(args, image, "serve")
		docker(args...)
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if err := exec.Command("docker", "exec", container, "/usr/local/bin/armari", "healthcheck").Run(); err == nil {
				break
			}
			time.Sleep(time.Second)
		}
		if err := exec.Command("docker", "exec", container, "/usr/local/bin/armari", "healthcheck").Run(); err != nil {
			t.Fatalf("container healthcheck failing: %v\n%s", err, docker("logs", container))
		}
		// Open the remote listener: the library starts offline.
		docker("exec", container, "/usr/local/bin/armari", "privacy", "set", "--library-network-mode", "no_upstream")
		mapped := docker("port", container, "8443/tcp")
		_, p, ok := strings.Cut(strings.Split(mapped, "\n")[0], ":")
		if !ok {
			t.Fatalf("cannot parse published port %q", mapped)
		}
		port = p
		acWaitTCP(t, "127.0.0.1:"+port, 30*time.Second)
	})

	acStep(t, "healthz_readyz_and_pat_mcp", func(t *testing.T) {
		hc := acHTTPClient(pool)
		for _, path := range []string{"/healthz", "/readyz"} {
			resp, err := hc.Get("https://localhost:" + port + path)
			if err != nil {
				t.Fatalf("GET %s: %v\n%s", path, err, docker("logs", container))
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s: %d", path, resp.StatusCode)
			}
		}
		out := docker("exec", container, "/usr/local/bin/armari", "token", "create", "--label", "docker-smoke", "--scopes", "armari:read", "--json")
		i := strings.Index(out, `"plaintext":"`)
		if i < 0 {
			t.Fatalf("no plaintext in token output: %s", out)
		}
		pat := out[i+len(`"plaintext":"`):]
		pat = pat[:strings.Index(pat, `"`)]
		req, _ := http.NewRequest(http.MethodPost, "https://localhost:"+port+"/api/v1/ops/app.get", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+pat)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PAT call against the container: %d", resp.StatusCode)
		}
	})
}
