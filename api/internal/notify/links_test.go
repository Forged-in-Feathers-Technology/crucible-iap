// SPDX-License-Identifier: AGPL-3.0-or-later
package notify

import (
	"strings"
	"testing"
)

// Every channel sends the run page, never a link that acts by itself.
func TestPlanMessages_LinkToRunPageOnly(t *testing.T) {
	n := testNotifier()
	page := "https://crucible.example.com/runs/r1"
	for status, want := range map[string]string{
		"unconfirmed":      "confirm or discard",
		"pending_approval": "approve or discard",
	} {
		d := &runData{id: "r1", stackName: "net", status: status}
		for channel, msg := range map[string]string{
			"slack":  n.planSlackMessage(d),
			"gotify": n.planGotifyMessage(d),
			"ntfy":   n.planNtfyMessage(d),
			"email":  n.planEmailBody(d),
		} {
			if strings.Contains(msg, "chatops") || strings.Contains(msg, "token=") {
				t.Errorf("%s %s: message carries an action link: %s", channel, status, msg)
			}
			if !strings.Contains(msg, page) || !strings.Contains(strings.ToLower(msg), want) {
				t.Errorf("%s %s: want the run page and %q, got: %s", channel, status, want, msg)
			}
		}
	}
}
