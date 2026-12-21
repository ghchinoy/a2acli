// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/spf13/cobra"
)

var chatSkillID string

// setupChatCmd builds the interactive multi-turn `chat` REPL command (a2ac-srx).
func setupChatCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "chat [url]",
		Aliases: []string{"repl"},
		GroupID: GroupMessaging,
		Short:   "Start an interactive multi-turn chat REPL with an agent",
		Long: `Launch an interactive Bubble Tea v2 chat session against an A2A agent.

Context IDs are tracked automatically across turns so follow-up messages stay
in the same conversation thread. When an agent pauses in input-required state,
the active task ID is carried onto your next message; once a task completes,
subsequent turns continue via the conversation's context ID.

Slash commands inside the session:
  /help       Show available REPL commands
  /card       Display the connected AgentCard summary and skills
  /context    Show the current context ID and active task ID
  /new        Start a fresh conversation (clears context and history)
  /exit       Exit the chat session (also Ctrl+C or Esc)

In non-interactive mode (--output text, --output json, --no-tui, or piped
stdin), chat reads one message per line from stdin and emits one response per
turn.`,
		Example: `  a2acli chat --service-url http://localhost:9001
  a2acli chat http://localhost:9001 --skill assistant
  a2acli chat --env prod --context <contextID>
  printf "hello\nfollow up\n/exit\n" | a2acli chat -o json -u http://localhost:9001`,
		Args: cobra.MaximumNArgs(1),
		Run:  runChat,
	}
	cmd.Flags().StringVarP(&chatSkillID, "skill", "s", "", "Optional skill ID to attach to each turn")
	return cmd
}

type chatSessionState struct {
	contextID string
	taskID    string // active non-terminal task (e.g. input-required)
	skillID   string
}

type chatTurnResult struct {
	Text      string                `json:"text,omitempty"`
	State     a2a.TaskState         `json:"state,omitempty"`
	TaskID    string                `json:"taskId,omitempty"`
	ContextID string                `json:"contextId,omitempty"`
	Raw       a2a.SendMessageResult `json:"result,omitempty"`
	Err       error                 `json:"-"`
}

func runChat(cmd *cobra.Command, args []string) {
	if len(args) > 0 && args[0] != "" {
		serviceURL = args[0]
	}
	ctx := withTenantContext(cmd.Context())

	card, err := resolveAgentCard(ctx, serviceURL)
	if err != nil {
		fatalf("failed to resolve AgentCard", err, "Ensure the A2A server is running at "+serviceURL)
	}

	client, err := createClient(ctx, card)
	if err != nil {
		fatalf("failed to create client", err, "Verify your --token or configuration settings")
	}

	state := &chatSessionState{
		contextID: contextID,
		taskID:    targetTaskID,
		skillID:   chatSkillID,
	}

	if disableTUI || outputMode != "tui" || !isTTY() || isStdinPiped() {
		if err := runLineChatREPL(ctx, client, card, state, os.Stdin, os.Stdout); err != nil {
			fatalf("chat session failed", err, "")
		}
		return
	}

	m := newChatModel(ctx, client, card, state)
	p := tea.NewProgram(m)
	if _, err := p.Run(); err != nil {
		fatalf("interactive chat failed", err, "Retry with --output text for non-interactive line mode")
	}
}

// executeChatTurn sends one user message, updates state (contextID & active
// taskID), and returns the agent's rendered response.
func executeChatTurn(ctx context.Context, client *a2aclient.Client, state *chatSessionState, text string) chatTurnResult {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	if state.contextID != "" {
		msg.ContextID = state.contextID
	}
	if state.taskID != "" {
		msg.TaskID = a2a.TaskID(state.taskID)
	}

	req := &a2a.SendMessageRequest{
		Message: msg,
		Config:  buildSendConfig(false),
	}
	if state.skillID != "" {
		req.Metadata = map[string]any{"skillId": state.skillID}
	}

	result, err := client.SendMessage(ctx, req)
	if err != nil {
		return chatTurnResult{Err: err}
	}
	return applyChatResult(state, result)
}

func applyChatResult(state *chatSessionState, result a2a.SendMessageResult) chatTurnResult {
	out := chatTurnResult{Raw: result}
	switch r := result.(type) {
	case *a2a.Task:
		out.State = r.Status.State
		out.TaskID = string(r.ID)
		out.ContextID = r.ContextID
		if r.ContextID != "" {
			state.contextID = r.ContextID
		}
		if r.Status.State == a2a.TaskStateInputRequired || r.Status.State == a2a.TaskStateAuthRequired {
			state.taskID = string(r.ID)
		} else {
			state.taskID = ""
		}
		out.Text = extractTaskDisplayText(r)
	case *a2a.Message:
		out.TaskID = string(r.TaskID)
		out.ContextID = r.ContextID
		if r.ContextID != "" {
			state.contextID = r.ContextID
		}
		state.taskID = ""
		out.Text = extractPartsText(r.Parts)
	}
	return out
}

func extractTaskDisplayText(task *a2a.Task) string {
	var chunks []string
	for _, art := range task.Artifacts {
		if t := extractPartsText(art.Parts); t != "" {
			chunks = append(chunks, t)
		}
	}
	if len(chunks) == 0 && task.Status.Message != nil {
		if t := extractPartsText(task.Status.Message.Parts); t != "" {
			chunks = append(chunks, t)
		}
	}
	if len(chunks) == 0 {
		return fmt.Sprintf("[%s]", task.Status.State)
	}
	return strings.Join(chunks, "\n")
}

func extractPartsText(parts []*a2a.Part) string {
	var out []string
	for _, p := range parts {
		if p == nil {
			continue
		}
		switch v := p.Content.(type) {
		case a2a.Text:
			if s := strings.TrimSpace(string(v)); s != "" {
				out = append(out, s)
			}
		case a2a.Data:
			if b, err := json.Marshal(v.Value); err == nil {
				out = append(out, string(b))
			}
		}
	}
	return strings.Join(out, "\n")
}

// handleChatSlashCommand processes built-in /slash REPL commands.
// Returns (handled, shouldQuit, outputText).
func handleChatSlashCommand(input string, card *a2a.AgentCard, state *chatSessionState) (bool, bool, string) {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return false, false, ""
	}
	fields := strings.Fields(trimmed)
	cmd := strings.ToLower(fields[0])
	switch cmd {
	case "/exit", "/quit", "/q":
		return true, true, "Goodbye."
	case "/help", "/?":
		return true, false, strings.Join([]string{
			"REPL Commands:",
			"  /help      Show this help message",
			"  /card      Show connected AgentCard summary & skills",
			"  /context   Show current context ID and active task ID",
			"  /new       Start a fresh conversation (resets context/task)",
			"  /exit      Exit chat session",
		}, "\n")
	case "/new", "/clear":
		state.contextID = ""
		state.taskID = ""
		return true, false, "Started a new conversation."
	case "/context":
		ctxLabel := state.contextID
		if ctxLabel == "" {
			ctxLabel = "(none yet)"
		}
		taskLabel := state.taskID
		if taskLabel == "" {
			taskLabel = "(none)"
		}
		return true, false, fmt.Sprintf("Context: %s | Active Task: %s", ctxLabel, taskLabel)
	case "/card":
		var lines []string
		lines = append(lines, fmt.Sprintf("Agent: %s (v%s)", card.Name, card.Version))
		if card.Description != "" {
			lines = append(lines, "Description: "+card.Description)
		}
		if len(card.Skills) > 0 {
			names := make([]string, 0, len(card.Skills))
			for _, s := range card.Skills {
				names = append(names, s.ID)
			}
			lines = append(lines, "Skills: "+strings.Join(names, ", "))
		}
		return true, false, strings.Join(lines, "\n")
	default:
		return true, false, fmt.Sprintf("Unknown command %q. Type /help for available commands.", cmd)
	}
}

// runLineChatREPL executes the non-interactive / piped line-oriented chat REPL.
func runLineChatREPL(ctx context.Context, client *a2aclient.Client, card *a2a.AgentCard, state *chatSessionState, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if handled, quit, reply := handleChatSlashCommand(line, card, state); handled {
			if !disableTUI && reply != "" {
				_, _ = fmt.Fprintln(out, reply)
			}
			if quit {
				return nil
			}
			continue
		}

		res := executeChatTurn(ctx, client, state, line)
		if res.Err != nil {
			if disableTUI {
				env := buildErrorEnvelope(classifyError(res.Err), res.Err.Error(), protocolErrorHint(res.Err, card, ""), res.Err)
				b, _ := json.Marshal(env)
				_, _ = fmt.Fprintln(out, string(b))
			} else {
				_, _ = fmt.Fprintf(out, "Error: %v\n", res.Err)
			}
			continue
		}

		if disableTUI {
			b, err := json.Marshal(a2a.StreamResponse{Event: res.Raw})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(out, string(b))
		} else {
			_, _ = fmt.Fprintf(out, "Agent: %s\n", res.Text)
		}
	}
	return scanner.Err()
}

// ── Bubble Tea v2 Interactive Model ─────────────────────────────────────────

type chatReplyMsg chatTurnResult

type chatModel struct {
	ctx      context.Context
	client   *a2aclient.Client
	card     *a2a.AgentCard
	state    *chatSessionState
	input    textinput.Model
	spinner  spinner.Model
	history  []string
	sending  bool
	quitting bool
	width    int
}

func newChatModel(ctx context.Context, client *a2aclient.Client, card *a2a.AgentCard, state *chatSessionState) chatModel {
	ti := textinput.New()
	ti.Placeholder = "Type a message (or /help, /new, /exit)..."
	ti.Prompt = "> "
	ti.Focus()
	ti.CharLimit = 4096
	ti.SetWidth(72)

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = StyleAccent.Lipgloss()

	return chatModel{
		ctx:     ctx,
		client:  client,
		card:    card,
		state:   state,
		input:   ti,
		spinner: sp,
		width:   80,
	}
}

func (m chatModel) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, m.spinner.Tick)
}

func (m chatModel) sendTurnCmd(text string) tea.Cmd {
	return func() tea.Msg {
		return chatReplyMsg(executeChatTurn(m.ctx, m.client, m.state, text))
	}
}

func (m chatModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		if w := msg.Width - 8; w > 20 {
			m.input.SetWidth(w)
		}
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case chatReplyMsg:
		m.sending = false
		if msg.Err != nil {
			hint := protocolErrorHint(msg.Err, m.card, "")
			line := fmt.Sprintf("%s %v", StyleFail.Render("Error:"), msg.Err)
			if hint != "" {
				line += "\n" + StyleMuted.Render("Hint: "+hint)
			}
			m.history = append(m.history, line)
		} else {
			m.history = append(m.history, fmt.Sprintf("%s %s", StyleAccent.Render("Agent:"), msg.Text))
		}
		return m, nil

	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "esc":
			m.quitting = true
			return m, tea.Quit
		case "enter":
			if m.sending {
				return m, nil
			}
			text := strings.TrimSpace(m.input.Value())
			m.input.Reset()
			if text == "" {
				return m, nil
			}
			if handled, quit, reply := handleChatSlashCommand(text, m.card, m.state); handled {
				if strings.HasPrefix(strings.ToLower(text), "/new") || strings.HasPrefix(strings.ToLower(text), "/clear") {
					m.history = nil
				}
				if reply != "" {
					m.history = append(m.history, StyleMuted.Render(reply))
				}
				if quit {
					m.quitting = true
					return m, tea.Quit
				}
				return m, nil
			}
			m.history = append(m.history, fmt.Sprintf("%s %s", StyleCommand.Render("You:"), text))
			m.sending = true
			return m, m.sendTurnCmd(text)
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m chatModel) View() tea.View {
	if m.quitting {
		return tea.NewView("")
	}

	header := fmt.Sprintf("%s %s", StyleAccent.Render("A2A Chat"), StyleCommand.Render(m.card.Name))
	if m.state.contextID != "" {
		header += fmt.Sprintf("  %s %s", StyleMuted.Render("context:"), StyleID.Render(m.state.contextID))
	}
	if m.state.taskID != "" {
		header += fmt.Sprintf("  %s %s", StyleMuted.Render("task:"), StyleID.Render(m.state.taskID))
	}

	start := 0
	if len(m.history) > 18 {
		start = len(m.history) - 18
	}
	body := strings.Join(m.history[start:], "\n\n")
	if body == "" {
		body = StyleMuted.Render("Connected. Send a message or type /help.")
	}

	footer := m.input.View()
	if m.sending {
		footer = fmt.Sprintf("%s %s", m.spinner.View(), StyleMuted.Render("Waiting for agent..."))
	}

	width := m.width - 4
	if width < 20 {
		width = 20
	}
	return tea.NewView(docStyle.Width(width).Render(fmt.Sprintf(
		"%s\n%s\n\n%s\n\n%s\n%s",
		header,
		StyleMuted.Render(strings.Repeat("─", min(width, 60))),
		body,
		footer,
		StyleMuted.Render("/help · /new · /context · /exit (ctrl+c)"),
	)))
}
