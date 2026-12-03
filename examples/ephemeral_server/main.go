// Command ephemeral_server spawns a temporary `relata serve`, runs a health
// check, then tears down.
//
// Requires the `relata` binary on $PATH (or RELATA_BIN).
//
// Usage:
//
//	go run ./examples/ephemeral_server
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/relatadb/sdk-go/v3/relata"
)

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func waitForPort(port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 500*time.Millisecond)
		if err == nil {
			c.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("server on port %d did not start within %s", port, timeout)
}

func main() {
	bin := flag.String("bin", getenv("RELATA_BIN", "relata"), "path to relata binary")
	flag.Parse()

	port, err := freePort()
	if err != nil {
		fmt.Printf("freePort: %v\n", err)
		os.Exit(1)
	}
	adminPort, err := freePort()
	if err != nil {
		fmt.Printf("freePort: %v\n", err)
		os.Exit(1)
	}
	// The server needs both tokens to start, but neither authenticates data
	// requests in 3.0: the client uses an API key minted below (#7184).
	bootToken, adminToken := "relata-test-boot", "relata-test-admin"

	fmt.Printf("Spawning %s serve on port %d ...\n", *bin, port)
	cmd := exec.Command(*bin, "serve")
	cmd.Env = append(os.Environ(),
		"RELATA_PORT="+fmt.Sprint(port),
		fmt.Sprintf("RELATA_ADMIN_BIND=127.0.0.1:%d", adminPort),
		"RELATA_BEARER_TOKEN="+bootToken,
		"RELATA_ADMIN_TOKEN="+adminToken,
		"RELATA_LOG_LEVEL=warn",
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Printf("spawn: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	for _, p := range []int{port, adminPort} {
		if err := waitForPort(p, 10*time.Second); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	fmt.Printf("Server ready at %s\n", url)

	token, err := mintAPIKey(fmt.Sprintf("http://127.0.0.1:%d", adminPort), adminToken)
	if err != nil {
		fmt.Printf("mint API key: %v\n", err)
		os.Exit(1)
	}

	client := relata.New(url, &relata.ClientOptions{
		BearerToken:    token,
		DefaultPurpose: "analytics",
		Timeout:        10 * time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	health, err := client.Health(ctx)
	if err != nil {
		fmt.Printf("health: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Health: status=%s  profile=%s  node=%s\n",
		health.Status, health.Profile, health.NodeID)
}

// mintAPIKey creates an API key on the admin listener (POST /admin/tokens),
// the same as `relata token create`.
func mintAPIKey(adminURL, adminToken string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, adminURL+"/admin/tokens",
		bytes.NewReader([]byte(`{"description":"ephemeral-example"}`)))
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
	return out.Secret, nil
}

func getenv(key, dflt string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return dflt
}
