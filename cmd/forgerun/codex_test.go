package main

import (
	"slices"
	"testing"
)

func TestCodexLoginUsesBundledCLIWithDeviceAuth(t *testing.T) {
	cmd := codexLoginSandboxCmd("/root/.codex")
	if cmd.Name != "npx" || !slices.Equal(cmd.Args, []string{"--yes", "--package=@openai/codex@0.177.4", "codex", "login", "--device-auth"}) ||
		cmd.Env["HOME"] != "/root" || cmd.Env["CODEX_HOME"] != "/root/.codex" {
		t.Fatalf("Codex login command = %+v", cmd)
	}
}
