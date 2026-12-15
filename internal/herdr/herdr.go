package herdr

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const SourceName = "mem"

type PaneInfo struct {
	ID          string `json:"id"`
	TabID       string `json:"tab_id,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Title       string `json:"title"`
	Cwd         string `json:"cwd"`
	SessionID   string `json:"session_id,omitempty"`
	SessionPath string `json:"session_path,omitempty"`
	Status      string `json:"status,omitempty"`
	Focused     bool   `json:"focused,omitempty"`
}

func Available() bool {
	_, err := exec.LookPath("herdr")
	return err == nil
}

// ReportMetadata pushes a discrete state token to Herdr's sidebar using one fixed --source ("mem")
// and enforcing Herdr's 80-character cap. Safe no-op if herdr or HERDR_PANE_ID is unavailable.
func ReportMetadata(paneID, token string, seq int) error {
	if paneID == "" {
		paneID = os.Getenv("HERDR_PANE_ID")
	}
	if paneID == "" || !Available() {
		return nil
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil
	}
	if len(tok) > 80 {
		tok = tok[:80]
	}
	args := []string{
		"pane", "report-metadata",
		"--pane", paneID,
		"--token", tok,
		"--source", SourceName,
		"--seq", fmt.Sprintf("%d", seq),
	}
	cmd := exec.Command("herdr", args...)
	return cmd.Run()
}

// SnapshotPanes queries `herdr api snapshot` if Herdr is installed, returning active agent panes.
func SnapshotPanes() []PaneInfo {
	if !Available() {
		return nil
	}
	out, err := exec.Command("herdr", "api", "snapshot").Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	return ParseSnapshot(out)
}

// ParseSnapshot decodes `herdr api snapshot` JSON (v0.9+ result.snapshot.agents) as well as legacy flat shapes.
func ParseSnapshot(data []byte) []PaneInfo {
	var envelope struct {
		Result struct {
			Snapshot struct {
				Agents []struct {
					PaneID        string `json:"pane_id"`
					TabID         string `json:"tab_id"`
					WorkspaceID   string `json:"workspace_id"`
					Agent         string `json:"agent"`
					AgentStatus   string `json:"agent_status"`
					Cwd           string `json:"cwd"`
					Focused       bool   `json:"focused"`
					TerminalTitle string `json:"terminal_title"`
					Tokens        struct {
						Label   string `json:"label"`
						Session string `json:"session"`
					} `json:"tokens"`
					AgentSession *struct {
						Kind  string `json:"kind"`
						Value string `json:"value"`
					} `json:"agent_session"`
				} `json:"agents"`
			} `json:"snapshot"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &envelope) == nil && len(envelope.Result.Snapshot.Agents) > 0 {
		out := make([]PaneInfo, 0, len(envelope.Result.Snapshot.Agents))
		for _, a := range envelope.Result.Snapshot.Agents {
			title := strings.TrimSpace(a.Tokens.Session)
			if title == "" {
				title = strings.TrimSpace(a.Tokens.Label)
			}
			if title == "" {
				title = strings.TrimSpace(a.TerminalTitle)
			}
			var sessPath, sessID string
			if a.AgentSession != nil && strings.TrimSpace(a.AgentSession.Value) != "" {
				val := strings.TrimSpace(a.AgentSession.Value)
				if a.AgentSession.Kind == "path" || strings.HasSuffix(val, ".jsonl") {
					sessPath = val
					sessID = sessionIDFromPath(val)
				} else {
					sessID = val
				}
			}
			out = append(out, PaneInfo{
				ID:          a.PaneID,
				TabID:       a.TabID,
				WorkspaceID: a.WorkspaceID,
				Title:       title,
				Cwd:         a.Cwd,
				SessionID:   sessID,
				SessionPath: sessPath,
				Status:      a.AgentStatus,
				Focused:     a.Focused,
			})
		}
		return out
	}

	var payload struct {
		Panes []PaneInfo `json:"panes"`
	}
	if json.Unmarshal(data, &payload) == nil && len(payload.Panes) > 0 {
		return payload.Panes
	}
	var flat []PaneInfo
	if json.Unmarshal(data, &flat) == nil {
		return flat
	}
	return nil
}

// sessionIDFromPath extracts the session UUID from a Pi/Claude JSONL path like
// ".../2026-12-15T06-19-22-420Z_01a2785b-0bb3-71cc-82ec-c6d7832c660c.jsonl".
func sessionIDFromPath(p string) string {
	base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
	if idx := strings.LastIndex(base, "_"); idx >= 0 && idx+1 < len(base) {
		return base[idx+1:]
	}
	return base
}
