package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/depak7/forgerun/internal/sandbox"
)

// Codex runs OpenAI's Codex CLI in non-interactive mode. API keys and
// ChatGPT subscription credentials go through forgerun's host-side proxy.
type Codex struct{}

var (
	_ Agent             = (*Codex)(nil)
	_ Continuer         = (*Codex)(nil)
	_ Replier           = (*Codex)(nil)
	_ CredentialOptions = (*Codex)(nil)
)

func (c *Codex) ID() string                  { return "codex" }
func (c *Codex) Image() string               { return "depak7/forgerun-agent-codex:dev" }
func (c *Codex) Credential() string          { return "" }
func (c *Codex) CredentialOptions() []string { return []string{"ChatGPT sign-in", "CODEX_API_KEY"} }
func (c *Codex) WritesReply()                {}

const (
	codexAccessEnv  = "CODEX_CHATGPT_ACCESS_TOKEN"
	codexAccountEnv = "CODEX_CHATGPT_ACCOUNT_ID"
)

func (c *Codex) SecretsFor(name, value string) ([]sandbox.Secret, error) {
	switch name {
	case "CODEX_API_KEY":
		return []sandbox.Secret{{EnvVar: name, Value: value, AllowHosts: []string{"api.openai.com"}}}, nil
	case "ChatGPT sign-in":
		b, err := os.ReadFile(value)
		if err != nil {
			return nil, fmt.Errorf("reading Codex auth file: %w", err)
		}
		accessToken, accountID, err := CodexChatGPTCredentials(b)
		if err != nil {
			return nil, fmt.Errorf("Codex ChatGPT sign-in is missing; run `forgerun codex login` on this worker: %w", err)
		}
		return []sandbox.Secret{
			{EnvVar: codexAccessEnv, Value: accessToken, AllowHosts: []string{"chatgpt.com"}},
			{EnvVar: codexAccountEnv, Value: accountID, AllowHosts: []string{"chatgpt.com"}},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported Codex credential %q", name)
	}
}

// CodexChatGPTCredentials extracts only the values Forgerun's host proxy
// needs from the Codex CLI login cache. It deliberately never returns the
// refresh token.
func CodexChatGPTCredentials(data []byte) (accessToken, accountID string, err error) {
	var auth struct {
		AuthMode string `json:"auth_mode"`
		Tokens   struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(data, &auth); err != nil {
		return "", "", err
	}
	if auth.AuthMode != "chatgpt" || auth.Tokens.AccessToken == "" || auth.Tokens.AccountID == "" {
		return "", "", fmt.Errorf("auth cache has no ChatGPT access token and account ID")
	}
	return auth.Tokens.AccessToken, auth.Tokens.AccountID, nil
}

func (c *Codex) Secrets(key string) []sandbox.Secret {
	secrets, _ := c.SecretsFor("CODEX_API_KEY", key)
	return secrets
}

func (c *Codex) StatePaths() []string { return []string{"/root/.codex"} }

func (c *Codex) Run(ctx context.Context, sb sandbox.Sandbox, req Request, logs io.Writer) error {
	ev := &codexEvents{logs: logs}
	err := sb.Stream(ctx, codexCmd(req.Dir, codexArgs(req)), ev)
	ev.flush()
	if req.Reply != nil {
		_, _ = io.WriteString(req.Reply, ev.reply())
	}
	return ev.result(err)
}

func (c *Codex) Continue(ctx context.Context, sb sandbox.Sandbox, dir, prompt string) (string, error) {
	ev := &codexEvents{logs: io.Discard}
	out, err := sb.Run(ctx, codexCmd(dir, codexArgs(Request{Prompt: prompt, Continue: true, ReadOnly: true})))
	_, _ = ev.Write([]byte(out))
	ev.flush()
	if err := ev.result(err); err != nil {
		return "", err
	}
	return ev.reply(), nil
}

func codexCmd(dir string, args []string) sandbox.Cmd {
	return sandbox.Cmd{
		Name: "sh",
		Args: append([]string{"-c", `if [ -n "${CODEX_CHATGPT_ACCESS_TOKEN:-}" ] && [ -n "${CODEX_CHATGPT_ACCOUNT_ID:-}" ]; then mkdir -p "$CODEX_HOME"; now=$(date -u +%Y-%m-%dT%H:%M:%SZ); printf '{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"%s","refresh_token":null,"id_token":null,"account_id":"%s"},"last_refresh":"%s"}\n' "$CODEX_CHATGPT_ACCESS_TOKEN" "$CODEX_CHATGPT_ACCOUNT_ID" "$now" > "$CODEX_HOME/auth.json"; chmod 600 "$CODEX_HOME/auth.json"; fi; exec codex "$@" < /dev/null`, "codex"}, args...),
		Dir:  dir,
		Env:  map[string]string{"HOME": "/root", "CODEX_HOME": "/root/.codex"},
	}
}

func codexArgs(req Request) []string {
	sandboxMode := "workspace-write"
	if req.ReadOnly {
		sandboxMode = "read-only"
	}
	// The secret proxy rewrites HTTPS requests but does not proxy WebSockets.
	// The guest VM is the outer security boundary; let the CLI use its
	// workspace sandbox and give package installation network access.
	args := []string{"exec", "--json", "--sandbox", sandboxMode, "-c", "sandbox_workspace_write.network_access=true", "-c", "model_providers.openai.supports_websockets=false"}
	if req.ModelID != "" && req.ModelID != "auto" {
		args = append(args, "--model", req.ModelID)
	}
	if req.Continue {
		args = append(args, "resume", "--last")
	}
	return append(args, req.Prompt)
}

type codexEvent struct {
	Type string `json:"type"`
	Item struct {
		Type             string `json:"type"`
		Text             string `json:"text"`
		Command          string `json:"command"`
		AggregatedOutput string `json:"aggregated_output"`
	} `json:"item"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

type codexEvents struct {
	logs      io.Writer
	pending   []byte
	replyText strings.Builder
	failure   string
}

func (e *codexEvents) Write(p []byte) (int, error) {
	e.pending = append(e.pending, p...)
	start := 0
	for i, b := range e.pending {
		if b == '\n' {
			e.line(strings.TrimSuffix(string(e.pending[start:i]), "\r"))
			start = i + 1
		}
	}
	if start > 0 {
		e.pending = append(e.pending[:0], e.pending[start:]...)
	}
	return len(p), nil
}

func (e *codexEvents) flush() {
	if line := strings.TrimSpace(string(e.pending)); line != "" {
		e.line(line)
	}
	e.pending = nil
}

func (e *codexEvents) line(line string) {
	var ev codexEvent
	if json.Unmarshal([]byte(line), &ev) != nil {
		fmt.Fprintln(e.logs, line)
		return
	}
	switch ev.Type {
	case "item.completed":
		switch ev.Item.Type {
		case "agent_message":
			if ev.Item.Text != "" {
				if e.replyText.Len() > 0 {
					e.replyText.WriteByte('\n')
				}
				e.replyText.WriteString(ev.Item.Text)
				fmt.Fprintln(e.logs, ev.Item.Text)
			}
		case "command_execution":
			if ev.Item.Command != "" {
				fmt.Fprintf(e.logs, "$ %s\n", ev.Item.Command)
			}
			if ev.Item.AggregatedOutput != "" {
				fmt.Fprint(e.logs, ev.Item.AggregatedOutput)
			}
		}
	case "turn.failed", "error":
		e.failure = ev.Error.Message
		if e.failure != "" {
			fmt.Fprintf(e.logs, "Error: %s\n", e.failure)
		}
	}
}

func (e *codexEvents) reply() string { return strings.TrimSpace(e.replyText.String()) }

func (e *codexEvents) result(err error) error {
	if e.failure != "" {
		return fmt.Errorf("codex: %s", e.failure)
	}
	if err != nil {
		return fmt.Errorf("codex: %w", err)
	}
	return nil
}
