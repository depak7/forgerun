package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/depak7/forgerun/internal/agent"
	"github.com/depak7/forgerun/internal/sandbox"
)

// codexCmd handles Codex sign-in by downloading the pinned CLI into a
// temporary sandbox. The worker host needs no Codex installation or agent
// image build.
func codexCmd(args []string) error {
	if len(args) != 1 || args[0] != "login" {
		return fmt.Errorf("usage: forgerun codex login")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	kind, err := sandboxName(os.Getenv("FORGERUN_SANDBOX"))
	if err != nil {
		return err
	}
	backend, err := chooseBackend(kind, defaultStateDir("codex-login"))
	if err != nil {
		return err
	}
	if err := backend.EnsureRuntime(ctx); err != nil {
		return fmt.Errorf("sandbox runtime: %w", err)
	}
	codexHome := "/root/.codex"
	sb, err := backend.New(ctx, fmt.Sprintf("forgerun-codex-login-%d", time.Now().Unix()), sandbox.Config{
		Image: "node:22-bookworm-slim", CPUs: 1, MemoryMiB: 1024, MaxLifetime: 15 * time.Minute,
	})
	if err != nil {
		return fmt.Errorf("starting Codex sign-in sandbox: %w", err)
	}
	defer sb.Destroy()
	if err := sb.WriteFile(ctx, filepath.Join(codexHome, "config.toml"), []byte("cli_auth_credentials_store = \"file\"\n")); err != nil {
		return fmt.Errorf("preparing Codex sign-in: %w", err)
	}
	fmt.Fprintln(os.Stdout, "Codex ChatGPT sign-in uses device authorization. Open the URL and enter the code shown below.")
	err = sb.Stream(ctx, codexLoginSandboxCmd(codexHome), os.Stdout)
	if err != nil {
		return fmt.Errorf("Codex device sign-in: %w (device authentication may need to be enabled in your ChatGPT security settings)", err)
	}
	data, err := sb.Run(ctx, sandbox.Cmd{Name: "cat", Args: []string{filepath.Join(codexHome, "auth.json")}})
	if err != nil {
		return fmt.Errorf("reading completed Codex sign-in: %w", err)
	}
	if _, _, err := agent.CodexChatGPTCredentials([]byte(data)); err != nil {
		return fmt.Errorf("Codex sign-in did not produce ChatGPT credentials: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("finding home directory: %w", err)
	}
	loginHome := filepath.Join(home, ".forgerun", "codex")
	if err := os.MkdirAll(loginHome, 0o700); err != nil {
		return fmt.Errorf("creating Forgerun Codex home: %w", err)
	}
	if err := os.Chmod(loginHome, 0o700); err != nil {
		return fmt.Errorf("protecting Forgerun Codex home: %w", err)
	}
	authPath := filepath.Join(loginHome, "auth.json")
	if err := os.WriteFile(authPath, []byte(data), 0o600); err != nil {
		return fmt.Errorf("saving Codex sign-in: %w", err)
	}
	if err := os.Chmod(authPath, 0o600); err != nil {
		return fmt.Errorf("protecting Codex sign-in: %w", err)
	}
	fmt.Fprintln(os.Stdout, "Codex ChatGPT sign-in is ready for Forgerun on this worker.")
	return nil
}

func codexLoginSandboxCmd(codexHome string) sandbox.Cmd {
	return sandbox.Cmd{
		// Keep this CLI version in sync with images/agent-codex/Dockerfile.
		Name: "npx", Args: []string{"--yes", "--package=@openai/codex@0.177.4", "codex", "login", "--device-auth"},
		Env: map[string]string{"HOME": "/root", "CODEX_HOME": codexHome},
	}
}
