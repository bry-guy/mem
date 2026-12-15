package herdr

import "testing"

func TestParseSnapshotRealHerdrShape(t *testing.T) {
	raw := []byte(`{
		"id": "cli:api:snapshot",
		"result": {
			"snapshot": {
				"agents": [
					{
						"pane_id": "wA:p2",
						"tab_id": "wA:t2",
						"workspace_id": "wA",
						"agent": "pi",
						"agent_status": "working",
						"cwd": "/Users/brain/dev/mem",
						"focused": true,
						"terminal_title": "π - mem - mem",
						"tokens": {"label": "π:mem", "prefix": "π", "session": "mem"},
						"agent_session": {
							"agent": "pi",
							"kind": "path",
							"source": "herdr:pi",
							"value": "/Users/brain/.pi/agent/sessions/--Users-brain-dev-mem--/2026-12-15T06-19-22-420Z_01a2785b-0bb3-71cc-82ec-c6d7832c660c.jsonl"
						}
					},
					{
						"pane_id": "w2:p1",
						"tab_id": "w2:t1",
						"workspace_id": "w2",
						"agent": "pi",
						"agent_status": "idle",
						"cwd": "/Users/brain/.pi/agent/pi-projects/pi-web-ecosystem",
						"focused": false,
						"terminal_title": "π - pi-web-responsiveness - pi-web-ecosystem",
						"tokens": {"label": "π:pi-web-responsiveness", "session": "pi-web-responsiveness"},
						"agent_session": null
					}
				]
			}
		}
	}`)

	panes := ParseSnapshot(raw)
	if len(panes) != 2 {
		t.Fatalf("expected 2 panes, got %d", len(panes))
	}
	if panes[0].ID != "wA:p2" || panes[0].Title != "mem" || panes[0].Status != "working" || !panes[0].Focused {
		t.Fatalf("unexpected pane[0]: %+v", panes[0])
	}
	if panes[0].SessionID != "01a2785b-0bb3-71cc-82ec-c6d7832c660c" {
		t.Fatalf("expected extracted session ID, got %q", panes[0].SessionID)
	}
	if panes[1].ID != "w2:p1" || panes[1].Title != "pi-web-responsiveness" || panes[1].SessionID != "" {
		t.Fatalf("unexpected pane[1]: %+v", panes[1])
	}
}
