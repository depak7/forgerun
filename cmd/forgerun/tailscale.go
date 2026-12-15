package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/depak7/forgerun/internal/doctor"
)

const tailscaleTarget = "http://127.0.0.1:8080"

type tailscaleState struct {
	path string
	doctor.Tailscale
}

func inspectTailscale() tailscaleState {
	path, err := exec.LookPath("tailscale")
	if err != nil && goruntime.GOOS == "darwin" {
		appCLI := "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		if st, statErr := os.Stat(appCLI); statErr == nil && !st.IsDir() {
			path, err = appCLI, nil
		}
	}
	s := tailscaleState{path: path}
	if err != nil {
		return s
	}
	s.Installed = true
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var status struct {
		BackendState string `json:"BackendState"`
		Self         struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if out, runErr := tailscaleOutput(ctx, path, "status", "--json"); runErr == nil && json.Unmarshal(out, &status) == nil {
		s.Connected = strings.EqualFold(status.BackendState, "Running")
		s.DNSName = status.Self.DNSName
	}
	ctx, cancel = context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if out, runErr := tailscaleOutput(ctx, path, "serve", "status", "--json"); runErr == nil {
		var config map[string]any
		if json.Unmarshal(out, &config) == nil {
			s.ServeConfigured, s.ForgerunServed = inspectServeConfig(config)
		}
	}
	return s
}

func inspectServeConfig(value any) (configured, forgerun bool) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			switch strings.ToLower(key) {
			case "web", "tcp":
				if entries, ok := child.(map[string]any); ok && len(entries) > 0 {
					configured = true
				} else if entries, ok := child.([]any); ok && len(entries) > 0 {
					configured = true
				}
			}
			if key == "Proxy" {
				if target, ok := child.(string); ok && sameTailscaleTarget(target) {
					forgerun = true
				}
			}
			childConfigured, childForgerun := inspectServeConfig(child)
			configured = configured || childConfigured
			forgerun = forgerun || childForgerun
		}
	case []any:
		for _, child := range v {
			childConfigured, childForgerun := inspectServeConfig(child)
			configured = configured || childConfigured
			forgerun = forgerun || childForgerun
		}
	}
	return configured, forgerun
}

func sameTailscaleTarget(target string) bool {
	return strings.TrimRight(target, "/") == tailscaleTarget
}

func tailscaleOutput(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "TAILSCALE_BE_CLI=1")
	return cmd.Output()
}

// offerTailscaleSetup asks on the controlling terminal (the installer may have
// piped stdin) and only creates a Serve route after explicit consent.
func offerTailscaleSetup(state tailscaleState) tailscaleState {
	if !state.Installed || state.ForgerunServed || state.ServeConfigured {
		return state
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return state
	}
	defer tty.Close()
	fmt.Fprintln(tty, "Set up private Tailscale access to Forgerun?")
	fmt.Fprintln(tty, "Only devices in your tailnet can reach it. This shares local port 8080 with Tailscale Serve.")
	fmt.Fprint(tty, "Set up now? [y/N] ")
	answer, err := bufio.NewReader(tty).ReadString('\n')
	if err != nil && err != io.EOF {
		return state
	}
	if !strings.EqualFold(strings.TrimSpace(answer), "y") && !strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return state
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if !state.Connected {
		fmt.Fprintln(tty, "Connecting this laptop to Tailscale. Complete sign-in if prompted.")
		if err := runTailscaleTTY(ctx, tty, state.path, "up"); err != nil {
			fmt.Fprintf(tty, "Tailscale sign-in did not complete: %v\n", err)
			return inspectTailscale()
		}
	}
	fmt.Fprintln(tty, "Sharing Forgerun privately with your tailnet...")
	if err := runTailscaleTTY(ctx, tty, state.path, "serve", "--bg", tailscaleTarget); err != nil {
		fmt.Fprintf(tty, "Could not set up Tailscale Serve: %v\n", err)
	}
	return inspectTailscale()
}

func runTailscaleTTY(ctx context.Context, tty *os.File, path string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "TAILSCALE_BE_CLI=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	return cmd.Run()
}
