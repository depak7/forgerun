package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodexArgs(t *testing.T) {
	got := codexArgs(Request{Prompt: "fix it"})
	want := []string{"exec", "--json", "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.network_access=true", "-c", "model_providers.openai.supports_websockets=false", "fix it"}
	if !slices.Equal(got, want) {
		t.Fatalf("codexArgs() = %v, want %v", got, want)
	}
	got = codexArgs(Request{Prompt: "plan", ModelID: "gpt-5.3-codex", Continue: true, ReadOnly: true})
	want = []string{"exec", "--json", "--sandbox", "read-only", "-c", "sandbox_workspace_write.network_access=true", "-c", "model_providers.openai.supports_websockets=false", "--model", "gpt-5.3-codex", "resume", "--last", "plan"}
	if !slices.Equal(got, want) {
		t.Fatalf("codex resume args = %v, want %v", got, want)
	}
}

func TestCodexSecretAndEvents(t *testing.T) {
	c := &Codex{}
	secrets := c.Secrets("secret")
	if c.ID() != "codex" || c.Credential() != "" || len(secrets) != 1 || secrets[0].Value != "secret" ||
		!slices.Equal(secrets[0].AllowHosts, []string{"api.openai.com"}) {
		t.Fatalf("Codex credential/proxy = %+v", secrets)
	}
	var logs strings.Builder
	ev := &codexEvents{logs: &logs}
	stream := "{\"type\":\"thread.started\",\"thread_id\":\"abc\"}\n" +
		"{\"type\":\"item.completed\",\"item\":{\"type\":\"command_execution\",\"command\":\"go test ./...\",\"aggregated_output\":\"ok\\n\"}}\n" +
		"{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"Done.\"}}\n"
	for i := 0; i < len(stream); i += 9 {
		if _, err := ev.Write([]byte(stream[i:min(i+9, len(stream))])); err != nil {
			t.Fatal(err)
		}
	}
	ev.flush()
	if ev.reply() != "Done." || !strings.Contains(logs.String(), "go test ./...") || !strings.Contains(logs.String(), "Done.") {
		t.Fatalf("reply=%q logs=%q", ev.reply(), logs.String())
	}
}

func TestCodexChatGPTAuthFileKeepsRefreshTokenHostSide(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	data := `{"auth_mode":"chatgpt","tokens":{"access_token":"access-only","refresh_token":"never-forward-this","account_id":"acct"}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Codex{}
	secrets, err := c.SecretsFor("ChatGPT sign-in", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(secrets) != 2 || secrets[0].Value != "access-only" || secrets[1].Value != "acct" {
		t.Fatalf("ChatGPT proxy secrets = %+v", secrets)
	}
	for _, secret := range secrets {
		if strings.Contains(secret.Value, "never-forward-this") || !slices.Equal(secret.AllowHosts, []string{"chatgpt.com"}) {
			t.Fatalf("unsafe ChatGPT proxy secret: %+v", secret)
		}
	}
	cmd := codexCmd("/repo", []string{"exec", "prompt"})
	if !strings.Contains(cmd.Args[1], `"refresh_token":null`) || !strings.Contains(cmd.Args[1], codexAccessEnv) {
		t.Fatalf("Codex guest auth setup should use a proxy placeholder and no refresh token: %v", cmd.Args)
	}
}

func TestCodexRejectsNonChatGPTAuthFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"auth_mode":"apikey"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Codex{}).SecretsFor("ChatGPT sign-in", path); err == nil {
		t.Fatal("API-key auth file accepted as ChatGPT subscription auth")
	}
}

func TestCodexFindsForgerunLoginWithoutEnvPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".forgerun", "codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"host-token","refresh_token":"host-refresh","account_id":"acct"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Codex{}
	secrets, err := NewSet(EnvCredentials{}, c).Secrets(context.Background(), c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(secrets) != 2 || secrets[0].Value != "host-token" || secrets[1].Value != "acct" {
		t.Fatalf("subscription secrets = %+v", secrets)
	}
}

func TestCodexCredentialOptions(t *testing.T) {
	c := &Codex{}
	if got := CredentialNames(c); got != "ChatGPT sign-in or CODEX_API_KEY" {
		t.Fatalf("CredentialNames = %q", got)
	}
	s, err := NewSet(StaticCredentials{"CODEX_API_KEY": "key"}, c).Secrets(context.Background(), c, "", false)
	if err != nil || len(s) != 1 || s[0].Value != "key" || s[0].EnvVar != "CODEX_API_KEY" {
		t.Fatalf("API-key fallback secrets=%+v err=%v", s, err)
	}
}

func TestCodexRegistered(t *testing.T) {
	if got := NewSet(nil, Builtin()...).IDs(); !slices.Contains(got, "codex") {
		t.Fatalf("Builtin IDs = %v", got)
	}
}
