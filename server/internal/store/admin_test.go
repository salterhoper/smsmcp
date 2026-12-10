package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/salterhoper/smsmcp/server/internal/ids"
)

// Disabling a phone must never claim "not sent" for a message the phone
// might have: only messages that never left the server fail.
func TestDisableDeviceResolvesHeldMessages(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	dev := activeDevice(t, st)
	if _, err := st.AddWebhookEndpoint(ctx, "https://example.com/hook"); err != nil {
		t.Fatal(err)
	}
	send := func(key string) Message {
		m, _, err := st.CreateOutboundMessage(ctx, CreateOutbound{APIKeyID: "k", IdempotencyKey: key, To: "+1555000", Body: key})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	queued, dispatched, accepted := send("q"), send("d"), send("a")
	for _, id := range []string{dispatched.ID, accepted.ID} {
		if err := st.MarkDispatched(ctx, id, time.Now().Add(time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AdvanceStatus(ctx, accepted.ID, dev, StatusAccepted, ""); err != nil {
		t.Fatal(err)
	}

	failed, unknown, err := st.DisableDevice(ctx, dev)
	if err != nil || failed != 1 || unknown != 1 {
		t.Fatalf("DisableDevice = %d, %d, %v; want 1, 1, nil", failed, unknown, err)
	}
	for id, want := range map[string]string{queued.ID: StatusFailed, dispatched.ID: StatusUnknown, accepted.ID: StatusAccepted} {
		if m, _ := st.GetMessage(ctx, id); m.Status != want {
			t.Errorf("%s: status %s, want %s", id, m.Status, want)
		}
	}
	var events int
	st.db.QueryRow(`SELECT COUNT(*) FROM events_outbox WHERE type IN ('sms.failed','sms.unknown')`).Scan(&events)
	if events != 2 {
		t.Errorf("outbox events = %d, want 2", events)
	}
	// The phone may still report the accepted one.
	if changed, _ := st.AdvanceStatus(ctx, accepted.ID, dev, StatusSent, ""); !changed {
		t.Error("late report for accepted message ignored")
	}
	if msgs, _ := st.Dispatchable(ctx, dev, 10); len(msgs) != 0 {
		t.Errorf("disabled device still has %d dispatchable messages", len(msgs))
	}
	if _, err := st.DeviceByTokenHash(ctx, ids.Hash("smd_x")); !errors.Is(err, ErrNotFound) {
		t.Errorf("disabled device token still accepted: %v", err)
	}
	// Repeating is harmless; unknown ids are reported.
	if f, u, err := st.DisableDevice(ctx, dev); err != nil || f+u != 0 {
		t.Errorf("second disable: %d %d %v", f, u, err)
	}
	if _, _, err := st.DisableDevice(ctx, "dev_nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown device: %v", err)
	}
}

// An inbound SMS can carry a carrier timestamp far in the past (the phone was
// offline). "Replies since now" must still find it.
func TestListMessagesStoredAfter(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	dev := activeDevice(t, st)
	before := time.Now().UnixMilli() - 1
	old := time.Now().Add(-time.Hour).UnixMilli()
	if _, _, err := st.InsertInbound(ctx, dev, "h1", "+1555000", "late reply", old); err != nil {
		t.Fatal(err)
	}
	byCarrier, _ := st.ListMessages(ctx, ListFilter{Direction: "in", After: before})
	byServer, _ := st.ListMessages(ctx, ListFilter{Direction: "in", StoredAfter: before, Oldest: true})
	if len(byCarrier) != 0 || len(byServer) != 1 {
		t.Fatalf("carrier-time filter found %d, server-time filter found %d; want 0 and 1", len(byCarrier), len(byServer))
	}
}

func TestAdminTokenAndSessions(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if ok, _ := st.HasAdminToken(ctx); ok {
		t.Fatal("fresh database has an admin token")
	}
	if ok, _ := st.CheckAdminTokenHash(ctx, ids.Hash("")); ok {
		t.Fatal("empty token accepted with no token configured")
	}
	st.SetAdminTokenHash(ctx, ids.Hash("sma_one"))
	if ok, _ := st.CheckAdminTokenHash(ctx, ids.Hash("sma_one")); !ok {
		t.Fatal("token rejected")
	}
	st.CreateAdminSession(ctx, "s1", time.Hour)
	st.CreateAdminSession(ctx, "expired", -time.Second)
	if ok, _ := st.AdminSessionValid(ctx, "s1"); !ok {
		t.Fatal("session not valid")
	}
	if ok, _ := st.AdminSessionValid(ctx, "expired"); ok {
		t.Fatal("expired session valid")
	}
	// A new token signs everyone out and the old token stops working.
	st.SetAdminTokenHash(ctx, ids.Hash("sma_two"))
	if ok, _ := st.AdminSessionValid(ctx, "s1"); ok {
		t.Fatal("session survived token rotation")
	}
	if ok, _ := st.CheckAdminTokenHash(ctx, ids.Hash("sma_one")); ok {
		t.Fatal("old token still accepted")
	}
}

func TestWebhookEndpoints(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	for _, bad := range []string{"", "example.com/hook", "ftp://example.com", "https://"} {
		if _, err := st.AddWebhookEndpoint(ctx, bad); !errors.Is(err, ErrBadWebhookURL) {
			t.Errorf("AddWebhookEndpoint(%q) = %v, want ErrBadWebhookURL", bad, err)
		}
	}
	e, err := st.AddWebhookEndpoint(ctx, " https://example.com/hook ")
	if err != nil || e.URL != "https://example.com/hook" {
		t.Fatalf("add: %+v %v", e, err)
	}
	dev := activeDevice(t, st)
	if _, _, err := st.InsertInbound(ctx, dev, "h", "+1555", "hi", 0); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveWebhookEndpoint(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveWebhookEndpoint(ctx, e.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
	o, err := st.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if o.Webhooks.Pending != 0 || o.Webhooks.Endpoints != 0 {
		t.Fatalf("removed endpoint still counted: %+v", o.Webhooks)
	}
}

func TestMCPRequestLogAndPrune(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	k, _, _ := st.CreateAPIKey(ctx, "agent")
	st.RecordMCPRequest(ctx, MCPRequest{APIKeyID: k.ID, Method: "tools/call", Tool: "send_sms", Params: `{"to":"+1"}`, DurationMs: 3})
	st.RecordMCPRequest(ctx, MCPRequest{APIKeyID: k.ID, Method: "tools/call", Tool: "get_message", Error: "not found"})
	st.RecordMCPRequest(ctx, MCPRequest{APIKeyID: "local", Method: "tools/list",
		CreatedAt: time.Now().Add(-31 * 24 * time.Hour).UnixMilli()})

	all, _ := st.ListMCPRequests(ctx, MCPFilter{})
	if len(all) != 3 || all[1].Tool != "get_message" || all[2].APIKeyName != "agent" {
		t.Fatalf("list: %+v", all)
	}
	if errs, _ := st.ListMCPRequests(ctx, MCPFilter{ErrorsOnly: true}); len(errs) != 1 {
		t.Fatalf("errors only: %d", len(errs))
	}
	if page, _ := st.ListMCPRequests(ctx, MCPFilter{BeforeID: all[0].ID, Limit: 1}); len(page) != 1 || page[0].ID != all[1].ID {
		t.Fatalf("paging: %+v", page)
	}
	o, _ := st.Overview(ctx)
	if o.MCP24h.Requests != 2 || o.MCP24h.Errors != 1 || o.MCP24h.ToolCall != 2 {
		t.Fatalf("overview mcp: %+v", o.MCP24h)
	}
	if err := st.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListMCPRequests(ctx, MCPFilter{}); len(left) != 2 {
		t.Fatalf("after prune: %d", len(left))
	}
}

func TestTouchAPIKey(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	k, _, _ := st.CreateAPIKey(ctx, "agent")
	if err := st.TouchAPIKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	keys, _ := st.ListAPIKeys(ctx)
	if keys[0].LastUsedAt == 0 {
		t.Fatal("last_used_at not set")
	}
}
