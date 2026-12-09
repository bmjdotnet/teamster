package server

import (
	"testing"

	"github.com/bmjdotnet/teamster/internal/mailbox"
)

// hookd posts MailboxEvent, WMSStatusChange and WMSFocusChange to its own /event
// over loopback, with _host set to the hub's own name and the CALLER's session
// id. Host and loopback-ness are exactly what those packets lie with, so they
// must never reach wake registration: for a remote lead they would turn the
// registered hub_not_local row into a hub-local no_pid one until the lead's
// next real hook event.

// syntheticRecords are the records hookd's own observers post (see
// wms.HookObserver and mailbox.Observer), shaped the way they are posted.
func syntheticRecords() map[string]map[string]interface{} {
	return map[string]map[string]interface{}{
		"MailboxEvent": {"hook_event_name": "MailboxEvent", "session_id": "L", "_host": "testhost",
			"tool_name": "mailbox_checkin", "_agent_name": "", "_tool_tag": "MAIL", "_tool_display": "x",
			"mailbox_agent_name": "", "mailbox_agent_id": "", "mailbox_agent_type": ""},
		"WMSStatusChange": {"hook_event_name": "WMSStatusChange", "session_id": "L", "_host": "testhost",
			"wms_entity_type": "outcome", "wms_entity_id": "o1", "wms_old_status": "pending", "wms_new_status": "active",
			"wms_session_id": "L", "wms_agent_name": "", "wms_host": ""},
		"WMSFocusChange": {"hook_event_name": "WMSFocusChange", "session_id": "L", "_host": "testhost",
			"_focus": "outcome o1: x"},
	}
}

func TestSyntheticEventsDoNotDisplaceARemoteLeadsRegistration(t *testing.T) {
	for kind, rec := range syntheticRecords() {
		h := newWakeHarness(t)
		h.post(t, "203.0.113.9:1", leadPrompt("L", map[string]interface{}{"_host": "remote-box-1"}))
		before := h.target(t, "L", "team-lead")
		if before == nil || before.Reach != mailbox.ReachNone || before.Reason != mailbox.ReasonHubNotLocal || before.Host != "remote-box-1" {
			t.Fatalf("%s: precondition, remote lead row = %+v", kind, before)
		}
		h.local(t, rec)
		after := h.target(t, "L", "team-lead")
		if after == nil || after.Reason != mailbox.ReasonHubNotLocal || after.Host != "remote-box-1" || after.PID != before.PID {
			t.Errorf("%s: a hookd-posted event displaced the remote lead's row: before %+v after %+v", kind, before, after)
		}
	}
}

// Nothing a hookd-posted event says may create a registration either.
func TestSyntheticEventsDoNotCreateARegistration(t *testing.T) {
	for kind, rec := range syntheticRecords() {
		h := newWakeHarness(t)
		h.local(t, rec)
		if got := h.target(t, "L", "team-lead"); got != nil {
			t.Errorf("%s: a hookd-posted event registered a wake target: %+v", kind, got)
		}
	}
}

// The other direction: a REAL hook event still registers exactly as before,
// including the legitimate hub-local lead whose client could not report a pid.
func TestRealEventsStillRegister(t *testing.T) {
	t.Run("hub-local lead without a pid registers no_pid", func(t *testing.T) {
		h := newWakeHarness(t)
		h.local(t, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "L"})
		got := h.target(t, "L", "team-lead")
		if got == nil || got.Reach != mailbox.ReachNone || got.Reason != mailbox.ReasonNoPID {
			t.Fatalf("hub-local pidless lead = %+v, want unreachable/no_pid", got)
		}
	})
	t.Run("hub-local lead with a pid is reachable", func(t *testing.T) {
		h := newWakeHarness(t)
		h.local(t, leadPrompt("L", nil))
		got := h.target(t, "L", "team-lead")
		if got == nil || got.Reach != mailbox.ReachSocket || got.PID != 4242 {
			t.Fatalf("hub-local lead = %+v, want cc_socket pid 4242", got)
		}
	})
	t.Run("remote lead registers hub_not_local", func(t *testing.T) {
		h := newWakeHarness(t)
		h.post(t, "203.0.113.9:1", leadPrompt("L", map[string]interface{}{"_host": "remote-box-1"}))
		got := h.target(t, "L", "team-lead")
		if got == nil || got.Reason != mailbox.ReasonHubNotLocal || got.Host != "remote-box-1" {
			t.Fatalf("remote lead = %+v", got)
		}
	})
}

// Fails closed, and cannot be spoofed into suppressing a real event: the guard
// reads only the event kind, an exact match on the three names hookd's own
// observers emit. A real client event carrying any other kind, a different
// spelling of one, or an invented "synthetic" field is treated as real and
// registers.
func TestEventKindGuardFailsClosed(t *testing.T) {
	cases := map[string]map[string]interface{}{
		"lowercased kind":        {"hook_event_name": "wmsstatuschange"},
		"unknown kind":           {"hook_event_name": "SomethingElse"},
		"claimed-synthetic flag": {"hook_event_name": "UserPromptSubmit", "_synthetic": true, "_hookd": true, "synthetic": true},
		"padded kind":            {"hook_event_name": " WMSStatusChange"},
	}
	for name, extra := range cases {
		h := newWakeHarness(t)
		ev := leadPrompt("L", map[string]interface{}{"_host": "remote-box-1"})
		for k, v := range extra {
			ev[k] = v
		}
		h.post(t, "203.0.113.9:1", ev)
		if got := h.target(t, "L", "team-lead"); got == nil || got.Reason != mailbox.ReasonHubNotLocal {
			t.Errorf("%s: a real event was suppressed: %+v", name, got)
		}
	}
}
