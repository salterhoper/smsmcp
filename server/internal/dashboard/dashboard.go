// Package dashboard serves the admin web UI at /dashboard/: live phone
// status, pairing, API keys, the MCP request log, messages and webhooks.
//
// Access needs the admin token that `smsmcp dashboard` prints. Logging in
// exchanges it for an HttpOnly, SameSite=Strict session cookie. Requests that
// change something must be JSON and, when the browser sends an Origin
// header, come from this same host, which together block cross-site forms.
package dashboard

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"rsc.io/qr"

	"github.com/salterhoper/smsmcp/server/internal/hub"
	"github.com/salterhoper/smsmcp/server/internal/ids"
	"github.com/salterhoper/smsmcp/server/internal/pairing"
	"github.com/salterhoper/smsmcp/server/internal/phone"
	"github.com/salterhoper/smsmcp/server/internal/store"
)

//go:embed static
var staticFiles embed.FS

// KeyID is the API key identity recorded for messages sent from the dashboard.
const KeyID = "dashboard"

const (
	cookieName = "smsmcp_session"
	sessionTTL = 7 * 24 * time.Hour
	maxBody    = 1600 // same limit as the send_sms tool
)

type Deps struct {
	Store     *store.Store
	Hub       *hub.Hub
	PublicURL string
	Version   string
	StartedAt time.Time
}

type handler struct{ Deps }

// Handler returns the dashboard, to be mounted at /dashboard/.
func Handler(d Deps) http.Handler {
	h := &handler{d}
	mux := http.NewServeMux()

	static, _ := fs.Sub(staticFiles, "static")
	files := http.StripPrefix("/dashboard/", http.FileServerFS(static))
	mux.HandleFunc("GET /dashboard/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})

	mux.HandleFunc("GET /dashboard/api/session", h.session)
	mux.HandleFunc("POST /dashboard/api/login", h.mutating(h.login))
	mux.HandleFunc("POST /dashboard/api/logout", h.mutating(h.logout))

	mux.HandleFunc("GET /dashboard/api/overview", h.auth(h.overview))
	mux.HandleFunc("GET /dashboard/api/devices", h.auth(h.devices))
	mux.HandleFunc("POST /dashboard/api/devices/{id}/disable", h.auth(h.mutating(h.disableDevice)))
	mux.HandleFunc("POST /dashboard/api/pairing", h.auth(h.mutating(h.newPairing)))
	mux.HandleFunc("GET /dashboard/api/keys", h.auth(h.keys))
	mux.HandleFunc("POST /dashboard/api/keys", h.auth(h.mutating(h.createKey)))
	mux.HandleFunc("POST /dashboard/api/keys/{id}/revoke", h.auth(h.mutating(h.revokeKey)))
	mux.HandleFunc("GET /dashboard/api/mcp-requests", h.auth(h.mcpRequests))
	mux.HandleFunc("GET /dashboard/api/messages", h.auth(h.messages))
	mux.HandleFunc("POST /dashboard/api/messages", h.auth(h.mutating(h.sendMessage)))
	mux.HandleFunc("GET /dashboard/api/webhooks", h.auth(h.webhooks))
	mux.HandleFunc("POST /dashboard/api/webhooks", h.auth(h.mutating(h.addWebhook)))
	mux.HandleFunc("POST /dashboard/api/webhooks/{id}/remove", h.auth(h.mutating(h.removeWebhook)))

	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// --- auth -------------------------------------------------------------------

func (h *handler) authenticated(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return false
	}
	ok, err := h.Store.AdminSessionValid(r.Context(), ids.Hash(c.Value))
	return err == nil && ok
}

func (h *handler) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.authenticated(r) {
			writeErr(w, http.StatusUnauthorized, "not signed in; open the dashboard and sign in with the token from `smsmcp dashboard`")
			return
		}
		next(w, r)
	}
}

// mutating guards requests that change state against cross-site requests.
// A cross-site HTML form can't send application/json, and browsers always
// send Origin on cross-origin fetches.
func (h *handler) mutating(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			writeErr(w, http.StatusUnsupportedMediaType, "send a JSON body with Content-Type: application/json")
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || u.Host != r.Host {
				writeErr(w, http.StatusForbidden, "cross-origin request refused")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next(w, r)
	}
}

func (h *handler) session(w http.ResponseWriter, r *http.Request) {
	has, err := h.Store.HasAdminToken(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"authenticated": h.authenticated(r), "token_configured": has, "version": h.Version})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &in) {
		return
	}
	ok, err := h.Store.CheckAdminTokenHash(r.Context(), ids.Hash(strings.TrimSpace(in.Token)))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		// Tokens are 32 random bytes, so this only slows down scripted typos.
		time.Sleep(500 * time.Millisecond)
		writeErr(w, http.StatusUnauthorized, "wrong token; run `smsmcp dashboard` on the server to get a new one")
		return
	}
	sid := ids.Secret("sms", 32)
	if err := h.Store.CreateAdminSession(r.Context(), ids.Hash(sid), sessionTTL); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: sid, Path: "/dashboard", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r),
	})
	writeJSON(w, map[string]bool{"ok": true})
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_ = h.Store.DeleteAdminSession(r.Context(), ids.Hash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/dashboard", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r)})
	writeJSON(w, map[string]bool{"ok": true})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// --- views ------------------------------------------------------------------

func (h *handler) overview(w http.ResponseWriter, r *http.Request) {
	o, err := h.Store.Overview(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"overview":   o,
		"connected":  len(h.Hub.Connections()),
		"version":    h.Version,
		"public_url": h.PublicURL,
		"started_at": h.StartedAt.UnixMilli(),
		"now":        time.Now().UnixMilli(),
	})
}

type deviceView struct {
	store.Device
	Connected   bool   `json:"connected"`
	ConnectedAt int64  `json:"connected_at,omitempty"`
	RemoteAddr  string `json:"remote_addr,omitempty"`
}

func (h *handler) devices(w http.ResponseWriter, r *http.Request) {
	devs, err := h.Store.ListDevices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	conns := h.Hub.Connections()
	out := make([]deviceView, 0, len(devs))
	for _, d := range devs {
		v := deviceView{Device: d}
		if c, ok := conns[d.ID]; ok {
			v.Connected, v.ConnectedAt, v.RemoteAddr = true, c.ConnectedAt, c.RemoteAddr
		}
		out = append(out, v)
	}
	writeJSON(w, map[string]any{"devices": out})
}

func (h *handler) disableDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	failed, unknown, err := h.Store.DisableDevice(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no device with id "+id)
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.Hub.Disconnect(id, "device disabled")
	writeJSON(w, map[string]any{"ok": true, "failed": failed, "unknown": unknown})
}

func (h *handler) newPairing(w http.ResponseWriter, r *http.Request) {
	link, err := pairing.NewLink(r.Context(), h.Store, h.PublicURL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	code, err := qr.Encode(link, qr.M)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	code.Scale = 5 // shown at natural size: scaling a QR by a fraction blurs its modules
	writeJSON(w, map[string]any{
		"link":       link,
		"qr_png":     "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()),
		"expires_at": time.Now().Add(pairing.TokenTTL).UnixMilli(),
		"public_url": h.PublicURL,
	})
}

func (h *handler) keys(w http.ResponseWriter, r *http.Request) {
	keys, err := h.Store.ListAPIKeys(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if keys == nil {
		keys = []store.APIKey{}
	}
	writeJSON(w, map[string]any{"keys": keys, "mcp_url": h.PublicURL + "/mcp"})
}

func (h *handler) createKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		writeErr(w, http.StatusBadRequest, "give the key a name of 1-64 characters, e.g. the agent that will use it")
		return
	}
	k, secret, err := h.Store.CreateAPIKey(r.Context(), name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"key": k, "secret": secret, "mcp_url": h.PublicURL + "/mcp"})
}

func (h *handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	err := h.Store.RevokeAPIKey(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no active key with that id")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (h *handler) mcpRequests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.MCPFilter{APIKeyID: q.Get("key"), Tool: q.Get("tool"), ErrorsOnly: q.Get("errors") == "1"}
	f.BeforeID, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	reqs, err := h.Store.ListMCPRequests(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"requests": reqs})
}

func (h *handler) messages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.ListFilter{Direction: q.Get("direction"), Status: q.Get("status")}
	if n := strings.TrimSpace(q.Get("number")); n != "" {
		norm, err := phone.Normalize(n)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		f.Peer = norm
	}
	f.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	msgs, err := h.Store.ListMessages(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msgs == nil {
		msgs = []store.Message{}
	}
	writeJSON(w, map[string]any{"messages": msgs})
}

// sendMessage queues an SMS. The browser generates idempotency_key once per
// form submission, so a double click or a retried request sends only once.
func (h *handler) sendMessage(w http.ResponseWriter, r *http.Request) {
	var in struct {
		To             string `json:"to"`
		Body           string `json:"body"`
		DeviceID       string `json:"device_id"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if !decode(w, r, &in) {
		return
	}
	to, err := phone.Normalize(in.To)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	body := strings.TrimSpace(in.Body)
	switch {
	case body == "":
		writeErr(w, http.StatusBadRequest, "message is empty")
		return
	case utf8.RuneCountInString(body) > maxBody:
		writeErr(w, http.StatusBadRequest, "message is longer than "+strconv.Itoa(maxBody)+" characters")
		return
	case in.IdempotencyKey == "" || len(in.IdempotencyKey) > 128:
		writeErr(w, http.StatusBadRequest, "idempotency_key is required (1-128 characters)")
		return
	}
	m, created, err := h.Store.CreateOutboundMessage(r.Context(), store.CreateOutbound{
		APIKeyID: KeyID, IdempotencyKey: "user:" + in.IdempotencyKey, DeviceID: in.DeviceID, To: to, Body: body,
	})
	switch {
	case errors.Is(err, store.ErrIdemReused):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, store.ErrNoDevice):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if created {
		h.Hub.Notify()
	}
	writeJSON(w, map[string]any{"message": m, "duplicate": !created})
}

func (h *handler) webhooks(w http.ResponseWriter, r *http.Request) {
	ws, err := h.Store.WebhookStats(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"webhooks": ws})
}

func (h *handler) addWebhook(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if !decode(w, r, &in) {
		return
	}
	e, err := h.Store.AddWebhookEndpoint(r.Context(), in.URL)
	if errors.Is(err, store.ErrBadWebhookURL) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"webhook": e, "secret": e.Secret})
}

func (h *handler) removeWebhook(w http.ResponseWriter, r *http.Request) {
	err := h.Store.RemoveWebhookEndpoint(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no active webhook with that id")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// --- helpers ----------------------------------------------------------------

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// NewAdminToken creates and stores a fresh dashboard login token, signing
// out existing sessions, and returns the plaintext (shown once).
func NewAdminToken(ctx context.Context, st *store.Store) (string, error) {
	tok := ids.Secret("sma", 32)
	return tok, st.SetAdminTokenHash(ctx, ids.Hash(tok))
}
