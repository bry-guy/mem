package herdr

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const SourceName = "mem"

type PaneInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Cwd       string `json:"cwd"`
	SessionID string `json:"session_id,omitempty"`
	Status    string `json:"status,omitempty"`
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

// SnapshotPanes queries `herdr api snapshot` if Herdr is installed, returning active panes.
func SnapshotPanes() []PaneInfo {
	if !Available() {
		return nil
	}
	out, err := exec.Command("herdr", "api", "snapshot").Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	var payload struct {
		Panes []PaneInfo `json:"panes"`
	}
	if json.Unmarshal(out, &payload) == nil && len(payload.Panes) > 0 {
		return payload.Panes
	}
	var flat []PaneInfo
	if json.Unmarshal(out, &flat) == nil {
		return flat
	}
	return nil
}
