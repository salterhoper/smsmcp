package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/salterhoper/smsmcp/server/internal/ids"
	"github.com/salterhoper/smsmcp/server/internal/store"
)

func connect(t *testing.T, st *store.Store) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, stt := mcp.NewInMemoryTransports()
	if _, err := (&Server{Store: st}).New().Connect(ctx, stt, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestRequestsAreLogged(t *testing.T) {
	st := openStore(t)
	cs := connect(t, st)
	ctx := context.Background()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_devices", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_message", Arguments: map[string]any{"message_id": "msg_nope"}})
	if err != nil || !res.IsError {
		t.Fatalf("get_message on a missing id: %v %+v", err, res)
	}
	reqs, err := st.ListMCPRequests(ctx, store.MCPFilter{Tool: "get_message"})
	if err != nil || len(reqs) != 1 {
		t.Fatalf("logged get_message: %v %+v", err, reqs)
	}
	r := reqs[0]
	if r.APIKeyID != LocalKeyID || r.Method != "tools/call" || !strings.Contains(r.Params, "msg_nope") || r.Error == "" {
		t.Fatalf("log entry: %+v", r)
	}
	if all, _ := st.ListMCPRequests(ctx, store.MCPFilter{}); len(all) < 3 { // initialize + 2 calls
		t.Fatalf("expected initialize and both calls logged, got %+v", all)
	}
}

// A reply that reaches the phone late carries an old carrier timestamp; it
// must still end wait_for_reply.
func TestWaitForReplyFindsLateDeliveredSMS(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	tok := "smp_w"
	st.CreatePairingToken(ctx, ids.Hash(tok), time.Minute)
	dev, err := st.PairDevice(ctx, store.NewDevice{PairingTokenHash: ids.Hash(tok), Name: "p", PhoneNumber: "+255700000001",
		DeviceTokenHash: ids.Hash("smd_w"), VerifyCode: "1"})
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, st)
	go func() {
		time.Sleep(300 * time.Millisecond)
		st.InsertInbound(ctx, dev.ID, "late", "0711111111", "yes", time.Now().Add(-10*time.Minute).UnixMilli())
	}()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for_reply",
		Arguments: map[string]any{"from": "+255711111111", "timeout_seconds": 5}})
	if err != nil || res.IsError {
		t.Fatalf("wait_for_reply: %v %+v", err, res)
	}
	out, _ := res.StructuredContent.(map[string]any)
	if out["timed_out"] != false || out["message"] == nil {
		t.Fatalf("reply not found: %+v", res.StructuredContent)
	}
}
