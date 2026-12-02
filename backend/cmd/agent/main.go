// Command agent is the AegisFlow host agent. It enrolls once with a one-time
// token, stores the per-host bearer token in a 0600 config file, then sends
// heartbeats with bounded metrics and inventory. It never opens an inbound
// port and never accepts an arbitrary shell command.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

var version = "0.1.0-dev"

const (
	defaultHeartbeat = 15 * time.Second
	requestTimeout   = 20 * time.Second
)

type config struct {
	ServerURL  string `json:"serverUrl"`
	HostID     string `json:"hostId"`
	AgentToken string `json:"agentToken"`
	Name       string `json:"name"`
}

type enrollRequest struct {
	Token        string `json:"token"`
	Name         string `json:"name"`
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agentVersion"`
	Address      string `json:"address"`
}

type enrollResponse struct {
	HostID                   string `json:"hostId"`
	AgentToken               string `json:"agentToken"`
	HeartbeatIntervalSeconds int    `json:"heartbeatIntervalSeconds"`
}

type heartbeatRequest struct {
	AgentVersion string         `json:"agentVersion"`
	Metrics      map[string]any `json:"metrics"`
	Inventory    map[string]any `json:"inventory"`
}

type hostCommand struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

type heartbeatResponse struct {
	Commands []hostCommand `json:"commands"`
}

type envelope[T any] struct {
	Data T `json:"data"`
}

type commandResult struct {
	Status string         `json:"status"`
	Result map[string]any `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

func main() {
	var (
		serverURL   string
		enrollToken string
		name        string
		configPath  string
		insecure    bool
		allowHTTP   bool
		once        bool
		showVersion bool
	)
	flag.StringVar(&serverURL, "server", "", "AegisFlow base URL, for example https://aegis.example.com")
	flag.StringVar(&enrollToken, "enroll-token", "", "one-time enrollment token (first run only)")
	flag.StringVar(&name, "name", "", "host display name (default: hostname)")
	flag.StringVar(&configPath, "config", "", "config file path (default: next to the agent binary)")
	flag.BoolVar(&insecure, "insecure", false, "skip TLS certificate verification (development only)")
	flag.BoolVar(&allowHTTP, "allow-http", false, "allow a non-loopback http:// server URL (development only)")
	flag.BoolVar(&once, "once", false, "send one heartbeat and exit")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()
	if showVersion {
		fmt.Printf("aegisflow-agent %s\n", version)
		return
	}

	cfgPath, err := resolveConfigPath(configPath)
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Fatal(err)
		}
		if strings.TrimSpace(serverURL) == "" || strings.TrimSpace(enrollToken) == "" {
			log.Fatal("first run requires -server and -enroll-token")
		}
		cfg, err = enroll(serverURL, enrollToken, name, insecure, allowHTTP)
		if err != nil {
			log.Fatal(err)
		}
		if err = saveConfig(cfgPath, cfg); err != nil {
			log.Fatal(err)
		}
		log.Printf("enrolled host %s; config saved to %s", cfg.HostID, cfgPath)
	} else if serverURL != "" && strings.TrimRight(serverURL, "/") != cfg.ServerURL {
		cfg.ServerURL = strings.TrimRight(serverURL, "/")
		if err = saveConfig(cfgPath, cfg); err != nil {
			log.Fatal(err)
		}
	}

	client, err := newClient(cfg.ServerURL, insecure, allowHTTP)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	interval := defaultHeartbeat
	if once {
		if err = heartbeat(ctx, client, cfg, &interval); err != nil {
			log.Fatal(err)
		}
		return
	}
	if handled, serviceErr := runAsServiceIfNeeded(client, cfg, interval); handled {
		if serviceErr != nil {
			log.Fatal(serviceErr)
		}
		return
	}
	runAgent(ctx, client, cfg, interval)
}

func runAgent(ctx context.Context, client *http.Client, cfg config, interval time.Duration) {
	log.Printf("agent started; server=%s host=%s interval=%s", cfg.ServerURL, cfg.HostID, interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := heartbeat(ctx, client, cfg, &interval); err != nil && ctx.Err() == nil {
			log.Printf("heartbeat failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ticker.Reset(interval)
		}
	}
}

func resolveConfigPath(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(executable), "agent.json"), nil
}

func loadConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, err
	}
	var cfg config
	if err = json.Unmarshal(data, &cfg); err != nil {
		return config{}, fmt.Errorf("parse agent config: %w", err)
	}
	if cfg.ServerURL == "" || cfg.HostID == "" || cfg.AgentToken == "" {
		return config{}, errors.New("agent config is incomplete")
	}
	return cfg, nil
}

func saveConfig(path string, cfg config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func newClient(serverURL string, insecure, allowHTTP bool) (*http.Client, error) {
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme == "http" {
		host := parsed.Hostname()
		loopback := host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
		if !allowHTTP && !loopback {
			return nil, errors.New("non-loopback http server URL requires -allow-http")
		}
	}
	return &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: insecure,
		}},
	}, nil
}

func enroll(serverURL, token, name string, insecure, allowHTTP bool) (config, error) {
	client, err := newClient(serverURL, insecure, allowHTTP)
	if err != nil {
		return config{}, err
	}
	hostname, _ := os.Hostname()
	if strings.TrimSpace(name) == "" {
		name = hostname
	}
	request := enrollRequest{
		Token:        token,
		Name:         name,
		Hostname:     hostname,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: version,
	}
	var response envelope[enrollResponse]
	if err = postJSON(client, strings.TrimRight(serverURL, "/")+"/api/v1/agent/enroll", "", request, &response); err != nil {
		return config{}, err
	}
	if response.Data.HostID == "" || response.Data.AgentToken == "" {
		return config{}, errors.New("enrollment returned an incomplete response")
	}
	return config{
		ServerURL:  strings.TrimRight(serverURL, "/"),
		HostID:     response.Data.HostID,
		AgentToken: response.Data.AgentToken,
		Name:       name,
	}, nil
}

func heartbeat(ctx context.Context, client *http.Client, cfg config, interval *time.Duration) error {
	request := heartbeatRequest{
		AgentVersion: version,
		Metrics:      collectMetrics(),
		Inventory:    map[string]any{"collectedAt": time.Now().Unix()},
	}
	var response envelope[heartbeatResponse]
	if err := postJSON(client, cfg.ServerURL+"/api/v1/agent/heartbeat", cfg.AgentToken, request, &response); err != nil {
		return err
	}
	for _, command := range response.Data.Commands {
		result := executeCommand(ctx, command)
		_ = postJSON(client, cfg.ServerURL+"/api/v1/agent/commands/"+url.PathEscape(command.ID)+"/result",
			cfg.AgentToken, result, nil)
	}
	return nil
}

func postJSON(client *http.Client, endpoint, token string, body, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 256<<10))
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return fmt.Errorf("server returned %d: %s", response.StatusCode, strings.TrimSpace(string(data)))
	}
	if result == nil {
		return nil
	}
	if err = json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("decode server response: %w", err)
	}
	return nil
}
