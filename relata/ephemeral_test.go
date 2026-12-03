package relata_test

// EphemeralServer starts a relata serve process on a free port for tests.
//
// Usage:
//
//	func TestMyIntegration(t *testing.T) {
//	    srv := StartEphemeral(t)
//	    _ = srv.BaseURL // "http://127.0.0.1:<port>"
//	    _ = srv.Token   // API key minted on the admin listener
//	}

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"
)

// EphemeralServer holds the address and credentials of a spawned relata process.
type EphemeralServer struct {
	Port int
	// Token is an API key minted on the admin listener (the same as
	// `relata token create`). The boot RELATA_BEARER_TOKEN and the
	// RELATA_ADMIN_TOKEN never authenticate data requests in 3.0 (#7184).
	Token      string
	BaseURL    string
	AdminURL   string
	AdminToken string
	cmd        *exec.Cmd
}

// Stop kills the server process (called automatically via t.Cleanup).
func (s *EphemeralServer) Stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
}

// StartEphemeral spawns a relata server on a random port, waits for it to
// accept connections and mints an API key on its admin listener. It registers
// t.Cleanup to kill the process when the test ends.
//
// Set RELATA_BIN to override the binary path (default: "relata").
// RELATA_TEST_BOOT_TOKEN / RELATA_TEST_ADMIN_TOKEN override the start-up
// tokens (defaults "relata-test-boot" / "relata-test-admin").
func StartEphemeral(t *testing.T) *EphemeralServer {
	t.Helper()

	port, err := freePort()
	if err != nil {
		t.Fatalf("StartEphemeral: pick free port: %v", err)
	}
	adminPort, err := freePort()
	if err != nil {
		t.Fatalf("StartEphemeral: pick free admin port: %v", err)
	}

	bootToken := envOr("RELATA_TEST_BOOT_TOKEN", "relata-test-boot")
	adminToken := envOr("RELATA_TEST_ADMIN_TOKEN", "relata-test-admin")
	bin := envOr("RELATA_BIN", "relata")

	cmd := exec.Command(bin, "serve")
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("RELATA_PORT=%d", port),
		fmt.Sprintf("RELATA_ADMIN_BIND=127.0.0.1:%d", adminPort),
		fmt.Sprintf("RELATA_BEARER_TOKEN=%s", bootToken),
		fmt.Sprintf("RELATA_ADMIN_TOKEN=%s", adminToken),
		"RELATA_LOG_LEVEL=warn",
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("StartEphemeral: start %q: %v", bin, err)
	}

	srv := &EphemeralServer{
		Port:       port,
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		AdminURL:   fmt.Sprintf("http://127.0.0.1:%d", adminPort),
		AdminToken: adminToken,
		cmd:        cmd,
	}
	t.Cleanup(srv.Stop)

	deadline := time.Now().Add(10 * time.Second)
	for _, p := range []int{port, adminPort} {
		if !waitForPort(p, deadline) {
			t.Fatalf("StartEphemeral: relata port %d did not open within 10 s", p)
		}
	}
	key, err := mintAPIKey(srv.AdminURL, adminToken)
	if err != nil {
		t.Fatalf("StartEphemeral: mint API key: %v", err)
	}
	srv.Token = key
	return srv
}

func envOr(key, dflt string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return dflt
}

func waitForPort(port int, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// mintAPIKey creates an API key on the admin listener (POST /admin/tokens),
// the same as `relata token create`.
func mintAPIKey(adminURL, adminToken string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, adminURL+"/admin/tokens",
		bytes.NewReader([]byte(`{"description":"sdk-go-ephemeral"}`)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("POST /admin/tokens: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Secret == "" {
		return "", fmt.Errorf("POST /admin/tokens returned no secret")
	}
	return out.Secret, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port, nil
}
