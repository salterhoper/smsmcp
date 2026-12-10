package dashboard_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/salterhoper/smsmcp/server/internal/api"
	"github.com/salterhoper/smsmcp/server/internal/dashboard"
	"github.com/salterhoper/smsmcp/server/internal/hub"
	"github.com/salterhoper/smsmcp/server/internal/ids"
	"github.com/salterhoper/smsmcp/server/internal/mcpserver"
	"github.com/salterhoper/smsmcp/server/internal/store"
)

type env struct {
	t      *testing.T
	st     *store.Store
	srv    *httptest.Server
	client *http.Client
	token  string
}

func setup(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "dash.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := hub.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var srv *httptest.Server
	srv = httptest.NewServer(api.Router(api.Deps{
		Store: st, Hub: h, MCP: &mcpserver.Server{Store: st},
		Dashboard: dashboard.Handler(dashboard.Deps{Store: st, Hub: h, PublicURL: "http://phone.example", StartedAt: time.Now()}),
	}))
	t.Cleanup(srv.Close)
	tok, err := dashboard.NewAdminToken(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	return &env{t: t, st: st, srv: srv, client: &http.Client{Jar: jar}, token: tok}
}

func (e *env) do(method, path, body string, hdr map[string]string) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) login() {
	e.t.Helper()
	if code, out := e.do("POST", "/dashboard/api/login", `{"token":"`+e.token+`"}`, nil); code != 200 {
		e.t.Fatalf("login: %d %v", code, out)
	}
}

func TestDashboardRequiresLogin(t *testing.T) {
	e := setup(t)
	if code, _ := e.do("GET", "/dashboard/api/overview", "", nil); code != 401 {
		t.Fatalf("overview without session: %d", code)
	}
	if code, _ := e.do("POST", "/dashboard/api/login", `{"token":"sma_wrong"}`, nil); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	e.login()
	if code, out := e.do("GET", "/dashboard/api/overview", "", nil); code != 200 || out["overview"] == nil {
		t.Fatalf("overview: %d %v", code, out)
	}
	// The UI itself is served, and / points to it.
	resp, err := http.Get(e.srv.URL + "/dashboard/")
	if err != nil || resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("index: %v %v", err, resp)
	}
	resp.Body.Close()
	e.do("POST", "/dashboard/api/logout", `{}`, nil)
	if code, _ := e.do("GET", "/dashboard/api/overview", "", nil); code != 401 {
		t.Fatalf("after logout: %d", code)
	}
}

func TestDashboardRefusesCrossSite(t *testing.T) {
	e := setup(t)
	e.login()
	// A cross-site form can't set a JSON content type...
	req, _ := http.NewRequest("POST", e.srv.URL+"/dashboard/api/keys", strings.NewReader("name=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, _ := e.client.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form post: %d", resp.StatusCode)
	}
	// ...and a cross-origin fetch carries a foreign Origin.
	if code, _ := e.do("POST", "/dashboard/api/keys", `{"name":"x"}`, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Fatalf("foreign origin: %d", code)
	}
	if keys, _ := e.st.ListAPIKeys(context.Background()); len(keys) != 0 {
		t.Fatal("key created by a cross-site request")
	}
}

func TestDashboardKeysPairingAndSend(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.login()

	code, out := e.do("POST", "/dashboard/api/keys", `{"name":"claude"}`, map[string]string{"Origin": e.srv.URL})
	secret, _ := out["secret"].(string)
	if code != 200 || !strings.HasPrefix(secret, "smk_") {
		t.Fatalf("create key: %d %v", code, out)
	}
	if _, err := e.st.APIKeyBySecret(ctx, secret); err != nil {
		t.Fatalf("created key not usable: %v", err)
	}
	keyID := out["key"].(map[string]any)["id"].(string)
	if code, _ := e.do("POST", "/dashboard/api/keys/"+keyID+"/revoke", `{}`, nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := e.do("POST", "/dashboard/api/keys/"+keyID+"/revoke", `{}`, nil); code != 404 {
		t.Fatalf("second revoke: %d", code)
	}

	code, out = e.do("POST", "/dashboard/api/pairing", `{}`, nil)
	link, _ := out["link"].(string)
	qr, _ := out["qr_png"].(string)
	if code != 200 || !strings.HasPrefix(link, "smsmcp://pair?") || !strings.HasPrefix(qr, "data:image/png;base64,") {
		t.Fatalf("pairing: %d %v", code, out)
	}

	// Sending needs an active phone.
	send := `{"to":"+255711111111","body":"hello","idempotency_key":"form-1"}`
	if code, _ := e.do("POST", "/dashboard/api/messages", send, nil); code != 409 {
		t.Fatalf("send without phone: %d", code)
	}
	tok := "smp_dash"
	e.st.CreatePairingToken(ctx, ids.Hash(tok), time.Minute)
	dev, _ := e.st.PairDevice(ctx, store.NewDevice{PairingTokenHash: ids.Hash(tok), Name: "p", PhoneNumber: "+255700000001",
		DeviceTokenHash: ids.Hash("smd_d"), VerifyCode: "1"})
	e.st.ActivateDevice(ctx, dev.ID)

	// The same form submission twice sends once.
	_, first := e.do("POST", "/dashboard/api/messages", send, nil)
	_, second := e.do("POST", "/dashboard/api/messages", send, nil)
	id1 := first["message"].(map[string]any)["id"]
	if first["duplicate"] != false || second["duplicate"] != true || second["message"].(map[string]any)["id"] != id1 {
		t.Fatalf("double submit: %v / %v", first, second)
	}

	code, out = e.do("POST", "/dashboard/api/devices/"+dev.ID+"/disable", `{}`, nil)
	if code != 200 || out["failed"] != float64(1) {
		t.Fatalf("disable: %d %v", code, out)
	}
	if m, _ := e.st.GetMessage(ctx, id1.(string)); m.Status != store.StatusFailed {
		t.Fatalf("queued message after disable: %s", m.Status)
	}
}

func TestDashboardWebhooks(t *testing.T) {
	e := setup(t)
	e.login()
	if code, _ := e.do("POST", "/dashboard/api/webhooks", `{"url":"not a url"}`, nil); code != 400 {
		t.Fatalf("bad url: %d", code)
	}
	code, out := e.do("POST", "/dashboard/api/webhooks", `{"url":"https://example.com/h"}`, nil)
	if code != 200 || !strings.HasPrefix(out["secret"].(string), "whsec_") {
		t.Fatalf("add: %d %v", code, out)
	}
	_, list := e.do("GET", "/dashboard/api/webhooks", "", nil)
	if n := len(list["webhooks"].([]any)); n != 1 {
		t.Fatalf("list: %d", n)
	}
	id := out["webhook"].(map[string]any)["id"].(string)
	if code, _ := e.do("POST", "/dashboard/api/webhooks/"+id+"/remove", `{}`, nil); code != 200 {
		t.Fatalf("remove: %d", code)
	}
}
