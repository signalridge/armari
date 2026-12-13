//go:build acceptance && !windows

package e2e_test

// Local real-environment acceptance harness (make acceptance). Everything here
// drives the real armari binary as subprocesses on loopback with temp dirs and
// per-run self-signed certificates. It is not part of make check.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// acDevice is one armari installation (data dir, library dir, runtime dir,
// config) driven through the real binary, standing in for one physical device.
type acDevice struct {
	t       *testing.T
	name    string
	bin     string
	dataDir string
	libDir  string
	rtDir   string
	cfgPath string
	home    string
	logPath string
	env     []string

	srv     *exec.Cmd
	srvDone chan error
}

// acLogDir returns the directory acceptance logs are copied into: the
// ARMARI_ACCEPTANCE_LOG_DIR environment variable, or a per-test temp dir.
func acLogDir(t *testing.T) string {
	t.Helper()
	if d := os.Getenv("ARMARI_ACCEPTANCE_LOG_DIR"); d != "" {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("create log dir: %v", err)
		}
		return d
	}
	return t.TempDir()
}

// newACDevice prepares directories and environment for one device. cfgToml is
// written verbatim as the device's config.toml.
func newACDevice(t *testing.T, name, cfgToml string, extraEnv ...string) *acDevice {
	t.Helper()
	root := t.TempDir()
	d := &acDevice{
		t:       t,
		name:    name,
		bin:     buildTestBinary(t),
		dataDir: filepath.Join(root, "data"),
		libDir:  filepath.Join(root, "library"),
		rtDir:   filepath.Join(root, "runtime"),
		cfgPath: filepath.Join(root, "config.toml"),
		home:    filepath.Join(root, "home"),
	}
	for _, dir := range []string{d.home} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if cfgToml == "" {
		cfgToml = "config_version = 1\n"
	}
	if err := os.WriteFile(d.cfgPath, []byte(cfgToml), 0o600); err != nil {
		t.Fatal(err)
	}
	d.logPath = filepath.Join(acLogDir(t), fmt.Sprintf("%s-%s-serve.log", strings.ReplaceAll(t.Name(), "/", "_"), name))
	d.env = append(os.Environ(),
		"ARMARI_DATA_DIR="+d.dataDir,
		"ARMARI_LIBRARY_DIR="+d.libDir,
		"ARMARI_CONFIG="+d.cfgPath,
		"HOME="+d.home,
		"XDG_CONFIG_HOME="+filepath.Join(d.home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(d.home, ".local", "share"),
		"XDG_CACHE_HOME="+filepath.Join(d.home, ".cache"),
		"ARMARI_SECRET_STORE=memory",
	)
	d.env = append(d.env, extraEnv...)
	t.Cleanup(d.stopServe)
	return d
}

// run executes the armari CLI against this device and returns stdout.
func (d *acDevice) run(args ...string) ([]byte, error) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	full := append([]string{"--runtime-dir", d.rtDir}, args...)
	cmd := exec.CommandContext(ctx, d.bin, full...)
	cmd.Env = d.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.Bytes(), fmt.Errorf("%s %s: %w\nstdout: %s\nstderr: %s", d.name, strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.Bytes(), nil
}

// mustJSON runs the CLI with --json and decodes stdout into out (when non-nil).
func (d *acDevice) mustJSON(out any, args ...string) {
	d.t.Helper()
	b, err := d.run(append(args, "--json")...)
	if err != nil {
		d.t.Fatal(err)
	}
	if out == nil {
		return
	}
	if err := json.Unmarshal(b, out); err != nil {
		d.t.Fatalf("%s %s: decode %q: %v", d.name, strings.Join(args, " "), b, err)
	}
}

// initLibrary runs `armari library init` and returns the library UUID.
func (d *acDevice) initLibrary() string {
	d.t.Helper()
	var res struct {
		LibraryUUID string `json:"libraryUuid"`
		BindingID   string `json:"bindingId"`
	}
	d.mustJSON(&res, "library", "init")
	if res.LibraryUUID == "" {
		d.t.Fatalf("%s: library init returned no uuid", d.name)
	}
	return res.LibraryUUID
}

// bindingID returns the default library binding ID.
func (d *acDevice) bindingID() string {
	d.t.Helper()
	var res struct {
		Libraries []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"libraries"`
	}
	d.mustJSON(&res, "library", "list")
	if len(res.Libraries) == 0 {
		d.t.Fatalf("%s: library list is empty", d.name)
	}
	return res.Libraries[0].ID
}

// startServe starts `armari serve` as a child process and waits until ready.
func (d *acDevice) startServe(args ...string) {
	d.t.Helper()
	logf, err := os.Create(d.logPath)
	if err != nil {
		d.t.Fatal(err)
	}
	full := append([]string{"serve", "--runtime-dir", d.rtDir}, args...)
	cmd := exec.Command(d.bin, full...)
	cmd.Env = d.env
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		d.t.Fatalf("%s: start serve: %v", d.name, err)
	}
	d.srv = cmd
	d.srvDone = make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = logf.Close()
		d.srvDone <- err
	}()
	waitDaemonReady(d.t, d.rtDir)
}

// stopServe terminates the serve process this device started (by PID).
func (d *acDevice) stopServe() {
	if d.srv == nil || d.srv.Process == nil {
		return
	}
	_ = d.srv.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.srvDone:
	case <-time.After(25 * time.Second):
		_ = d.srv.Process.Kill()
		<-d.srvDone
	}
	d.srv = nil
}

// serveLog returns the current serve log contents.
func (d *acDevice) serveLog() string {
	b, _ := os.ReadFile(d.logPath)
	return string(b)
}

// setNetworkMode sets the library network mode (a remote listener only opens
// once at least one library is no longer offline).
func (d *acDevice) setNetworkMode(mode string) {
	d.t.Helper()
	d.mustJSON(nil, "privacy", "set", "--library-network-mode", mode)
}

// acGenTLS writes a fresh self-signed ECDSA certificate valid for localhost
// and 127.0.0.1 and returns the file paths and a pool trusting it.
func acGenTLS(t *testing.T) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}

// acHTTPClient returns a client that trusts pool and never follows redirects.
func acHTTPClient(pool *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
}

// acWaitTCP waits until addr accepts TCP connections.
func acWaitTCP(t *testing.T, addr string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not accept connections within %s", addr, within)
}

// acStep runs fn as a named subtest step and fails the parent when it fails.
func acStep(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	start := time.Now()
	ok := t.Run(name, fn)
	t.Logf("ACCEPTANCE step=%q ok=%v elapsed=%s", name, ok, time.Since(start).Round(time.Millisecond))
	if !ok {
		t.FailNow()
	}
}
